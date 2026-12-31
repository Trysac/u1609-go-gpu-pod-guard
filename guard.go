package gogpupodguard

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync/atomic"
	"time"
)

// ErrLimitReached is returned when a time or spending limit cancels the
// command before it exits on its own.
var ErrLimitReached = errors.New("gogpupodguard: limit reached")

// ErrDeleteFailed is returned when a pod could not be deleted and may still be
// running and charging.
var ErrDeleteFailed = errors.New("gogpupodguard: pod not deleted")

// ErrNotReady is returned when the provider did not report the pod as ready
// within Guard.MaxReadyWait.
var ErrNotReady = errors.New("gogpupodguard: pod not ready in time")

// commandEnv returns environ without the provider's API key: the rented command
// has no need for a key that can rent more pods. Windows ignores the case of
// variable names, so the comparison does too.
func commandEnv(environ []string) []string {
	return slices.DeleteFunc(slices.Clone(environ), func(entry string) bool {
		name, _, _ := strings.Cut(entry, "=")
		return strings.EqualFold(name, "RUNPOD_API_KEY")
	})
}

// cleanupTimeout bounds the cleanup of one pod, which does not use the
// caller's context.
const cleanupTimeout = 2 * time.Minute

// commandWaitDelay is how long the guard waits for output still held open by
// children of a command that has already stopped.
const commandWaitDelay = 5 * time.Second

// defaultMaxReadyWait is how long the guard waits for a pod to become ready.
const defaultMaxReadyWait = 15 * time.Minute

// defaultPollInterval is how long the guard waits between two Provider.Get
// calls while the pod is still starting.
const defaultPollInterval = 5 * time.Second

// Guard rents a pod, waits until it is ready, executes one command, and
// deletes the pod in a deferred cleanup that uses its own context.
type Guard struct {
	Provider     Provider
	Journal      *Journal
	Clock        Clock
	MaxUSD       float64
	MaxMinutes   time.Duration
	MaxHourlyUSD float64
	// PollInterval is the pause between two readiness checks. Zero selects
	// the default of five seconds.
	PollInterval time.Duration
	// MaxReadyWait is the longest wait for the pod to become ready. Zero
	// selects the default of fifteen minutes.
	MaxReadyWait time.Duration
}

// NewGuard returns a Guard with default settings.
func NewGuard(provider Provider, journal *Journal) *Guard {
	return &Guard{
		Provider: provider,
		Journal:  journal,
		Clock:    defaultClock(),
	}
}

// Run rents a pod, waits until it is ready, runs command, and deletes the pod.
//
// It returns the command's exit code and a nil error when the command exits
// normally, 3 if a limit cancelled it, or 4 if the pod could not be deleted.
// When Create fails, the pod may exist all the same, so Run looks for it by its
// tag and deletes it. A failed journal write is reported as an error, but it
// never prevents the deletion.
// If the provider returns a CrashError, Run returns at once without deleting
// the pod, so that Recover can delete it later.
func (g *Guard) Run(ctx context.Context, command []string, stdout, stderr io.Writer) (exitCode int, err error) {
	if len(command) == 0 {
		return 0, errors.New("gogpupodguard: no command")
	}
	if !validLimit(g.MaxUSD) || !validLimit(g.MaxHourlyUSD) || g.MaxMinutes < 0 {
		return 0, errors.New("gogpupodguard: limits must be finite and not negative")
	}
	if g.Clock == nil {
		g.Clock = defaultClock()
	}
	tag, err := newTag()
	if err != nil {
		return 0, fmt.Errorf("gogpupodguard: generate tag: %w", err)
	}
	if g.Journal != nil {
		if err := g.Journal.Intent(tag); err != nil {
			return 0, err
		}
	}
	pod, err := g.Provider.Create(ctx, tag)
	if err != nil {
		if isCrash(err) {
			return 0, err
		}
		return g.cleanLostCreate(tag, err)
	}
	if pod.ID == "" {
		return g.cleanLostCreate(tag, errNoPodID)
	}

	// The cleanup is registered as soon as a pod exists, before any later step
	// can fail, so that every exit deletes it. A crash error is the one
	// exception: it leaves the pod for Recover.
	defer func() {
		if isCrash(err) {
			return
		}
		delCtx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
		defer cancel()
		delErr := deletePod(delCtx, g.Clock, g.Provider, g.Journal, tag, pod.ID)
		if delErr == nil {
			return
		}
		if isCrash(delErr) {
			exitCode, err = 0, delErr
			return
		}
		if errors.Is(delErr, ErrDeleteFailed) {
			exitCode = 4
		}
		err = errors.Join(delErr, err)
	}()

	if g.Journal != nil {
		if err := g.Journal.Created(tag, pod.ID); err != nil {
			return 0, err
		}
	}

	if g.MaxHourlyUSD > 0 && pod.HourlyUSD > g.MaxHourlyUSD {
		return 3, fmt.Errorf("%w: pod hourly rate $%.2f exceeds max $%.2f", ErrLimitReached, pod.HourlyUSD, g.MaxHourlyUSD)
	}

	// Without a price neither spending limit can be applied, so the pod is
	// refused instead of running without the limit the caller asked for.
	if (g.MaxUSD > 0 || g.MaxHourlyUSD > 0) && !(pod.HourlyUSD > 0) {
		return 3, fmt.Errorf("%w: pod has no hourly price, so the spending limit cannot be applied", ErrLimitReached)
	}

	childCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	// limited records that a time or spending limit cancelled childCtx, so
	// that a cancellation of the caller's own context is reported differently.
	var limited atomic.Bool
	var limitDuration time.Duration
	if g.MaxMinutes > 0 {
		limitDuration = g.MaxMinutes
	}
	if g.MaxUSD > 0 {
		usdDur := spendDuration(g.MaxUSD, pod.HourlyUSD)
		if limitDuration == 0 || usdDur < limitDuration {
			limitDuration = usdDur
		}
	}
	if limitDuration > 0 {
		expired := g.Clock.After(limitDuration)
		select {
		case <-expired:
			limited.Store(true)
			cancel()
		default:
			go func() {
				select {
				case <-expired:
					limited.Store(true)
					cancel()
				case <-childCtx.Done():
				}
			}()
		}
	}

	// Wait until the provider reports the pod as ready; the command must never
	// run on a pod that is still starting.
	poll := g.PollInterval
	if poll <= 0 {
		poll = defaultPollInterval
	}
	maxWait := g.MaxReadyWait
	if maxWait <= 0 {
		maxWait = defaultMaxReadyWait
	}
	// A slow provider answer counts too, so the time is read from the clock as
	// well as from the waits.
	start := g.Clock.Now()
	for waited := time.Duration(0); ; waited += poll {
		current, getErr := g.Provider.Get(childCtx, pod.ID)
		if getErr != nil {
			if isCrash(getErr) {
				return 0, getErr
			}
			if limited.Load() {
				return 3, ErrLimitReached
			}
			if ctx.Err() != nil {
				return 1, fmt.Errorf("wait for pod %s: %w", pod.ID, ctx.Err())
			}
			return 1, fmt.Errorf("wait for pod %s: %w", pod.ID, getErr)
		}
		// Only the readiness is taken from this answer: the pod to delete is
		// always the one that Create returned.
		if current.Ready {
			break
		}
		if waited >= maxWait || g.Clock.Now().Sub(start) >= maxWait {
			return 1, fmt.Errorf("%w: pod %s after %s", ErrNotReady, pod.ID, maxWait)
		}
		select {
		case <-childCtx.Done():
			if limited.Load() {
				return 3, ErrLimitReached
			}
			return 1, fmt.Errorf("wait for pod %s: %w", pod.ID, ctx.Err())
		case <-g.Clock.After(poll):
		}
	}

	cmd := exec.CommandContext(childCtx, command[0], command[1:]...)
	cmd.Env = commandEnv(os.Environ())
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	// A child of the command can keep its output open after the command is
	// killed; without this bound the pod would stay alive as long as the child.
	cmd.WaitDelay = commandWaitDelay

	runErr := cmd.Run()
	if limited.Load() {
		return 3, ErrLimitReached
	}
	if runErr == nil || errors.Is(runErr, exec.ErrWaitDelay) {
		return 0, nil
	}
	var exitErr *exec.ExitError
	if errors.As(runErr, &exitErr) {
		// Windows gives a killed command exit code 1, so the cancellation is
		// checked before the code.
		if ctx.Err() != nil {
			return 1, fmt.Errorf("gogpupodguard: command stopped: %w", ctx.Err())
		}
		if code := exitErr.ExitCode(); code > 0 {
			return code, nil
		}
		// The command was killed by a signal: it has no exit code of its own.
		return 1, runErr
	}
	// The command never started, so its own exit code does not exist.
	return 1, runErr
}

// errNoPodID reports a provider answer that does not say which pod it is about.
var errNoPodID = errors.New("gogpupodguard: the provider returned no pod id")

func isCrash(err error) bool {
	var crash CrashError
	return errors.As(err, &crash)
}

func validLimit(usd float64) bool {
	return usd >= 0 && !math.IsInf(usd, 0)
}

// spendDuration is how long a pod can run before it spends maxUSD. The result
// is kept between one nanosecond and the longest duration, because a value that
// rounds to zero or overflows would switch the limit off.
func spendDuration(maxUSD, hourlyUSD float64) time.Duration {
	nanos := maxUSD / hourlyUSD * float64(time.Hour)
	if nanos >= math.MaxInt64 {
		return math.MaxInt64
	}
	return max(time.Duration(nanos), 1)
}

// cleanLostCreate handles a failed Create. The provider may have rented the pod
// before its answer was lost, so the pod is looked up by its tag and deleted.
func (g *Guard) cleanLostCreate(tag string, createErr error) (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()
	const attempts = 3
	var listErr error
	for attempt := 1; attempt <= attempts; attempt++ {
		var pods []Pod
		pods, listErr = g.Provider.List(ctx)
		if isCrash(listErr) {
			return 0, listErr
		}
		for _, pod := range pods {
			if pod.Name != tag {
				continue
			}
			delErr := deletePod(ctx, g.Clock, g.Provider, g.Journal, tag, pod.ID)
			if isCrash(delErr) {
				return 0, delErr
			}
			if errors.Is(delErr, ErrDeleteFailed) {
				return 4, errors.Join(delErr, createErr)
			}
			return 0, errors.Join(createErr, delErr)
		}
		if attempt == attempts || !pause(ctx, g.Clock, 2*time.Second) {
			break
		}
	}
	if listErr != nil {
		return 0, fmt.Errorf("create pod %s: %w; it may still be running because the pods could not be listed (%w): run recover", tag, createErr, listErr)
	}
	return 0, fmt.Errorf("create pod %s: %w; no pod with this name was found, but it may appear later: run recover", tag, createErr)
}

// deletePod deletes one pod and records it in journal, which may be nil. A
// deletion that fails wraps ErrDeleteFailed; a journal that cannot be written
// is reported without that error, because the pod is gone.
func deletePod(ctx context.Context, clock Clock, provider Provider, journal *Journal, tag, id string) error {
	var journalErr error
	if journal != nil {
		journalErr = journal.Deleting(tag, id)
	}
	if err := deleteWithRetry(ctx, clock, provider, id); err != nil {
		if isCrash(err) {
			return err
		}
		return errors.Join(fmt.Errorf("%w: delete pod %s: %w", ErrDeleteFailed, id, err), journalErr)
	}
	if journal != nil {
		journalErr = errors.Join(journalErr, journal.Deleted(tag, id))
	}
	return journalErr
}

// pause waits for d and reports whether ctx is still usable.
func pause(ctx context.Context, clock Clock, d time.Duration) bool {
	select {
	case <-ctx.Done():
	case <-clock.After(d):
	}
	return ctx.Err() == nil
}

// deleteWithRetry tries four times, waiting one, two and four seconds between
// the attempts so that a short outage or a rate limit can pass.
func deleteWithRetry(ctx context.Context, clock Clock, provider Provider, id string) error {
	if id == "" {
		// A provider could answer "not found" to an empty id, and that would
		// look like a deletion.
		return errNoPodID
	}
	const attempts = 4
	var err error
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 && !pause(ctx, clock, time.Second<<(attempt-1)) {
			return err
		}
		err = provider.Delete(ctx, id)
		if err == nil || errors.Is(err, ErrNotFound) {
			return nil
		}
		if isCrash(err) || ctx.Err() != nil {
			return err
		}
	}
	return err
}

func newTag() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "podguard-" + hex.EncodeToString(b[:]), nil
}
