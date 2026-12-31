package gogpupodguard_test

import (
	"bytes"
	"context"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Trysac/u1609-go-gpu-pod-guard"
)

// recordingClock fires at once, like fakeClock, and records every wait.
type recordingClock struct {
	fakeClock
	mu    sync.Mutex
	waits []time.Duration
}

func (c *recordingClock) After(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	c.waits = append(c.waits, d)
	c.mu.Unlock()
	return c.fakeClock.After(d)
}

func ownPods(t *testing.T, provider *gogpupodguard.Simulated) []gogpupodguard.Pod {
	t.Helper()
	provider.Fail = nil
	pods, err := provider.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var own []gogpupodguard.Pod
	for _, pod := range pods {
		if strings.HasPrefix(pod.Name, "podguard-") {
			own = append(own, pod)
		}
	}
	return own
}

func failOn(failing ...string) func(string) error {
	return func(step string) error {
		for _, f := range failing {
			if step == f {
				return errors.New(f + " failed")
			}
		}
		return nil
	}
}

func TestLostCreateAnswerIsCleanedAtOnce(t *testing.T) {
	provider := gogpupodguard.NewSimulated()
	foreign, err := provider.Create(context.Background(), "foreign-pod")
	if err != nil {
		t.Fatal(err)
	}
	provider.Fail = failOn("after Create")
	code, err := runGuardForTest(t, provider, openTestJournal(t), 0, 0, 0, exitCommand(0))
	if code != 0 || err == nil || !strings.Contains(err.Error(), "after Create failed") {
		t.Fatalf("code=%d err=%v; want 0 and the create error", code, err)
	}
	if own := ownPods(t, provider); len(own) != 0 {
		t.Fatalf("own pods = %v, want none", own)
	}
	if _, err := provider.Get(context.Background(), foreign.ID); err != nil {
		t.Fatalf("foreign pod: %v", err)
	}
}

func TestLostCreateAnswerRetriesDeletion(t *testing.T) {
	provider := gogpupodguard.NewSimulated()
	deletes := 0
	provider.Fail = func(step string) error {
		if step == "after Create" {
			return errors.New("lost answer")
		}
		if step == "before Delete" {
			deletes++
			if deletes < 3 {
				return errors.New("temporary delete failure")
			}
		}
		return nil
	}
	code, err := runGuardForTest(t, provider, openTestJournal(t), 0, 0, 0, exitCommand(0))
	if code != 0 || err == nil || errors.Is(err, gogpupodguard.ErrDeleteFailed) {
		t.Fatalf("code=%d err=%v; want 0 and only the create error", code, err)
	}
	if own := ownPods(t, provider); deletes != 3 || len(own) != 0 {
		t.Fatalf("deletes=%d own pods=%v; want 3, none", deletes, own)
	}
}

func TestLostCreateAnswerThatCannotBeDeleted(t *testing.T) {
	provider := gogpupodguard.NewSimulated()
	provider.Fail = failOn("after Create", "before Delete")
	code, err := runGuardForTest(t, provider, openTestJournal(t), 0, 0, 0, exitCommand(0))
	own := ownPods(t, provider)
	if len(own) != 1 {
		t.Fatalf("own pods = %v, want one", own)
	}
	if code != 4 || !errors.Is(err, gogpupodguard.ErrDeleteFailed) || !strings.Contains(err.Error(), own[0].ID) {
		t.Fatalf("code=%d err=%v; want 4 and the pod id", code, err)
	}
}

func TestCreateThatRentedNothing(t *testing.T) {
	provider := gogpupodguard.NewSimulated()
	provider.Fail = failOn("before Create")
	code, err := runGuardForTest(t, provider, openTestJournal(t), 0, 0, 0, exitCommand(0))
	if code != 0 || err == nil || !strings.Contains(err.Error(), "no pod with this name was found") {
		t.Fatalf("code=%d err=%v; want 0 and a clear error", code, err)
	}
}

func TestCrashWhileCleaningIsRecovered(t *testing.T) {
	for _, crashStep := range []string{"before List", "after List", "before Delete"} {
		t.Run(crashStep, func(t *testing.T) {
			provider := gogpupodguard.NewSimulated()
			journal := openTestJournal(t)
			crash := func(step string) error {
				if step == "after Create" {
					return errors.New("lost answer")
				}
				if step == crashStep {
					return gogpupodguard.CrashError{}
				}
				return nil
			}
			provider.Fail = crash
			var crashErr gogpupodguard.CrashError
			code, err := runGuardForTest(t, provider, journal, 0, 0, 0, exitCommand(0))
			if code != 0 || !errors.As(err, &crashErr) {
				t.Fatalf("code=%d err=%v; want 0 and a crash", code, err)
			}
			// Recover crashes at the same step, and a second one finishes.
			if err := gogpupodguard.Recover(context.Background(), provider, journal); !errors.As(err, &crashErr) {
				t.Fatalf("Recover = %v; want a crash", err)
			}
			if own := ownPods(t, provider); len(own) != 1 {
				t.Fatalf("own pods = %v, want one", own)
			}
			if err := gogpupodguard.Recover(context.Background(), provider, journal); err != nil {
				t.Fatal(err)
			}
			if own := ownPods(t, provider); len(own) != 0 {
				t.Fatalf("own pods = %v, want none", own)
			}
		})
	}
}

func TestDeletionWaitsBetweenAttempts(t *testing.T) {
	provider := gogpupodguard.NewSimulated()
	provider.Fail = failOn("before Delete")
	clock := &recordingClock{}
	g := gogpupodguard.NewGuard(provider, openTestJournal(t))
	g.Clock = clock
	code, err := g.Run(context.Background(), exitCommand(0), nil, nil)
	if code != 4 || !errors.Is(err, gogpupodguard.ErrDeleteFailed) {
		t.Fatalf("code=%d err=%v; want 4, ErrDeleteFailed", code, err)
	}
	want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}
	if len(clock.waits) != len(want) {
		t.Fatalf("waits = %v, want %v", clock.waits, want)
	}
	for i := range want {
		if clock.waits[i] != want[i] {
			t.Fatalf("waits = %v, want %v", clock.waits, want)
		}
	}
}

func TestPodThatNeverBecomesReadyIsDeleted(t *testing.T) {
	provider := &delayedReadyProvider{
		Simulated: gogpupodguard.NewSimulated(),
		notReady:  math.MaxInt,
		readyFile: filepath.Join(t.TempDir(), "ready"),
	}
	code, err := runGuardForTest(t, provider, openTestJournal(t), 0, 0, 0, exitCommand(0))
	if code != 1 || !errors.Is(err, gogpupodguard.ErrNotReady) {
		t.Fatalf("code=%d err=%v; want 1, ErrNotReady", code, err)
	}
	if own := ownPods(t, provider.Simulated); len(own) != 0 {
		t.Fatalf("own pods = %v, want none", own)
	}
}

// TestExtremeSpendingLimits checks that a limit that rounds to zero or
// overflows a duration still leaves a positive limit.
func TestExtremeSpendingLimits(t *testing.T) {
	for name, tc := range map[string]struct {
		maxUSD float64
		want   time.Duration
	}{
		"rounds to zero": {1e-300, 1},
		"overflows":      {1e300, math.MaxInt64},
		"normal":         {2, 2 * time.Hour},
	} {
		t.Run(name, func(t *testing.T) {
			clock := &recordingClock{}
			g := gogpupodguard.NewGuard(gogpupodguard.NewSimulated(), openTestJournal(t))
			g.Clock = clock
			g.MaxUSD = tc.maxUSD
			code, err := g.Run(context.Background(), exitCommand(0), nil, nil)
			if code != 3 || !errors.Is(err, gogpupodguard.ErrLimitReached) {
				t.Fatalf("code=%d err=%v; want 3, ErrLimitReached", code, err)
			}
			if len(clock.waits) == 0 || clock.waits[0] != tc.want {
				t.Fatalf("waits = %v, want first %v", clock.waits, tc.want)
			}
		})
	}
}

func TestInvalidLimitsRentNothing(t *testing.T) {
	for name, set := range map[string]func(*gogpupodguard.Guard){
		"negative usd":     func(g *gogpupodguard.Guard) { g.MaxUSD = -1 },
		"not a number":     func(g *gogpupodguard.Guard) { g.MaxUSD = math.NaN() },
		"infinite hourly":  func(g *gogpupodguard.Guard) { g.MaxHourlyUSD = math.Inf(1) },
		"negative minutes": func(g *gogpupodguard.Guard) { g.MaxMinutes = -time.Minute },
	} {
		t.Run(name, func(t *testing.T) {
			provider := gogpupodguard.NewSimulated()
			provider.Fail = func(step string) error {
				t.Errorf("provider called: %s", step)
				return nil
			}
			g := gogpupodguard.NewGuard(provider, openTestJournal(t))
			set(g)
			if _, err := g.Run(context.Background(), exitCommand(0), nil, nil); err == nil {
				t.Fatal("want an error")
			}
		})
	}
}

// freeProvider reports no hourly price.
type freeProvider struct{ *gogpupodguard.Simulated }

func (p freeProvider) Create(ctx context.Context, name string) (gogpupodguard.Pod, error) {
	pod, err := p.Simulated.Create(ctx, name)
	pod.HourlyUSD = 0
	return pod, err
}

func TestSpendingLimitNeedsAPrice(t *testing.T) {
	for name, limits := range map[string][2]float64{"total": {1, 0}, "hourly": {0, 1}} {
		t.Run(name, func(t *testing.T) {
			provider := freeProvider{gogpupodguard.NewSimulated()}
			code, err := runGuardForTest(t, provider, openTestJournal(t), limits[0], 0, limits[1], exitCommand(0))
			if code != 3 || err == nil || !strings.Contains(err.Error(), "no hourly price") {
				t.Fatalf("code=%d err=%v; want 3 and the reason", code, err)
			}
			if own := ownPods(t, provider.Simulated); len(own) != 0 {
				t.Fatalf("own pods = %v, want none", own)
			}
		})
	}
}

func TestJournalErrorIsReportedAndPodDeleted(t *testing.T) {
	provider := gogpupodguard.NewSimulated()
	journal := openTestJournal(t)
	provider.Fail = func(step string) error {
		if step == "after Get" {
			return journal.Close()
		}
		return nil
	}
	code, err := runGuardForTest(t, provider, journal, 0, 0, 0, exitCommand(0))
	if err == nil || !strings.Contains(err.Error(), "journal is closed") || errors.Is(err, gogpupodguard.ErrDeleteFailed) {
		t.Fatalf("code=%d err=%v; want a journal error only", code, err)
	}
	if own := ownPods(t, provider); len(own) != 0 {
		t.Fatalf("own pods = %v, want none", own)
	}
}

func TestJournalCutShortByACrash(t *testing.T) {
	path := filepath.Join(t.TempDir(), "journal.jsonl")
	if err := os.WriteFile(path, []byte("{\"op\":\"intent\",\"tag\":\"first\"}\n{\"op\":\"int"), 0o600); err != nil {
		t.Fatal(err)
	}
	journal, err := gogpupodguard.OpenJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	if err := journal.Intent("second"); err != nil {
		t.Fatal(err)
	}
	tags, err := journal.IntentTags(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(tags) != 2 || !tags["first"] || !tags["second"] {
		t.Fatalf("tags = %v, want first and second", tags)
	}
}

func TestRecoverCommandReportsFailedDeletion(t *testing.T) {
	t.Setenv("RUNPOD_API_KEY", "test-key")
	const tag = "podguard-0123456789abcdef"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if _, err := w.Write([]byte(`[{"id":"pod-7","name":"` + tag + `"}]`)); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	path := filepath.Join(t.TempDir(), "journal.jsonl")
	if err := os.WriteFile(path, []byte(`{"op":"intent","tag":"`+tag+`"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errBuf bytes.Buffer
	args := []string{"recover", "--provider", "runpod", "--base-url", server.URL, "--journal", path}
	if code := gogpupodguard.Run(context.Background(), args, &out, &errBuf); code != 4 {
		t.Fatalf("code = %d, want 4", code)
	}
	if !strings.Contains(errBuf.String(), "pod-7") {
		t.Fatalf("stderr %q does not name the pod", errBuf.String())
	}
}

func TestRunPodReadinessAndPrice(t *testing.T) {
	for name, tc := range map[string]struct {
		body  string
		ready bool
		price float64
	}{
		"initializing": {`{"id":"p","costPerHr":0.5,"desiredStatus":"RUNNING","publicIp":null,"portMappings":null}`, false, 0.5},
		"empty fields": {`{"id":"p","costPerHr":0.5,"desiredStatus":"RUNNING","publicIp":"","portMappings":{}}`, false, 0.5},
		"port mapped":  {`{"id":"p","costPerHr":"0.74","desiredStatus":"RUNNING","portMappings":{"22":10341}}`, true, 0.74},
		"public ip":    {`{"id":"p","desiredStatus":"RUNNING","publicIp":"100.65.0.119"}`, true, 0},
		"exited":       {`{"id":"p","desiredStatus":"EXITED","publicIp":"100.65.0.119"}`, false, 0},
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if _, err := w.Write([]byte(tc.body)); err != nil {
					t.Error(err)
				}
			}))
			defer server.Close()
			pod, err := gogpupodguard.NewRunPod(server.URL, "key").Get(context.Background(), "p")
			if err != nil {
				t.Fatal(err)
			}
			if pod.Ready != tc.ready || pod.HourlyUSD != tc.price {
				t.Fatalf("pod = %+v, want ready %v and price %v", pod, tc.ready, tc.price)
			}
		})
	}
}

func TestLimitFlagsOutOfRange(t *testing.T) {
	for _, flags := range [][]string{
		{"--max-usd", "-1"}, {"--max-usd", "NaN"}, {"--max-hourly-usd", "-1"},
		{"--max-minutes", "-1"}, {"--max-minutes", "9223372036854775807"}, {"--max-ready-minutes", "0"},
	} {
		var out, errBuf bytes.Buffer
		args := append([]string{"run", "--journal", filepath.Join(t.TempDir(), "j.jsonl")}, flags...)
		args = append(args, append([]string{"--"}, exitCommand(0)...)...)
		if code := gogpupodguard.Run(context.Background(), args, &out, &errBuf); code != 1 || !strings.Contains(errBuf.String(), "out of range") {
			t.Fatalf("%v: code=%d stderr=%q; want 1 and out of range", flags, code, errBuf.String())
		}
	}
}

// TestDocumentedCommandsRun runs each documented subcommand, not only its name
// in the usage text.
func TestDocumentedCommandsRun(t *testing.T) {
	journal := filepath.Join(t.TempDir(), "j.jsonl")
	run := append([]string{"run", "--max-usd", "1", "--max-minutes", "10", "--journal", journal, "--"}, exitCommand(0)...)
	for _, args := range [][]string{run, {"recover", "--journal", journal}, {"list"}, {"cost"}} {
		var out, errBuf bytes.Buffer
		if code := gogpupodguard.Run(context.Background(), args, &out, &errBuf); code != 0 {
			t.Fatalf("%v: code=%d stderr=%q; want 0", args, code, errBuf.String())
		}
	}
}

// noIDProvider loses the pod id in the answers of Create, Get or List.
type noIDProvider struct {
	*gogpupodguard.Simulated
	create, get, list bool
}

func (p noIDProvider) Create(ctx context.Context, name string) (gogpupodguard.Pod, error) {
	pod, err := p.Simulated.Create(ctx, name)
	if p.create {
		pod.ID = ""
	}
	return pod, err
}

func (p noIDProvider) Get(ctx context.Context, id string) (gogpupodguard.Pod, error) {
	pod, err := p.Simulated.Get(ctx, id)
	if p.get {
		pod.ID = ""
	}
	return pod, err
}

func (p noIDProvider) List(ctx context.Context) ([]gogpupodguard.Pod, error) {
	pods, err := p.Simulated.List(ctx)
	if p.list {
		for i := range pods {
			pods[i].ID = ""
		}
	}
	return pods, err
}

func TestMissingPodIDNeverLooksDeleted(t *testing.T) {
	for name, tc := range map[string]struct {
		create, get, list bool
		code, left        int
		wantErr           bool
	}{
		"get":             {get: true},
		"create":          {create: true, wantErr: true},
		"create and list": {create: true, list: true, code: 4, left: 1, wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			provider := noIDProvider{gogpupodguard.NewSimulated(), tc.create, tc.get, tc.list}
			code, err := runGuardForTest(t, provider, openTestJournal(t), 0, 0, 0, exitCommand(0))
			if code != tc.code || (err != nil) != tc.wantErr {
				t.Fatalf("code=%d err=%v; want %d, error %v", code, err, tc.code, tc.wantErr)
			}
			if own := ownPods(t, provider.Simulated); len(own) != tc.left {
				t.Fatalf("own pods = %v, want %d", own, tc.left)
			}
		})
	}
}

func TestRunPodRefusesAnEmptyID(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("request sent: %s %s", r.Method, r.URL.Path)
	}))
	defer server.Close()
	provider := gogpupodguard.NewRunPod(server.URL, "key")
	if err := provider.Delete(context.Background(), ""); err == nil {
		t.Error("Delete accepted an empty id")
	}
	if _, err := provider.Get(context.Background(), ""); err == nil {
		t.Error("Get accepted an empty id")
	}
}

// slowClock moves ten minutes every time it is read, like a provider that
// answers slowly.
type slowClock struct {
	fakeClock
	mu    sync.Mutex
	reads int
}

func (c *slowClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reads++
	return time.Unix(0, 0).Add(time.Duration(c.reads) * 10 * time.Minute)
}

func TestReadyWaitCountsSlowAnswers(t *testing.T) {
	provider := &delayedReadyProvider{
		Simulated: gogpupodguard.NewSimulated(),
		notReady:  math.MaxInt,
		readyFile: filepath.Join(t.TempDir(), "ready"),
	}
	g := gogpupodguard.NewGuard(provider, openTestJournal(t))
	g.Clock = &slowClock{}
	g.MaxReadyWait = 15 * time.Minute
	_, err := g.Run(context.Background(), exitCommand(0), nil, nil)
	if !errors.Is(err, gogpupodguard.ErrNotReady) || provider.getCount() != 2 {
		t.Fatalf("err=%v after %d reads; want ErrNotReady after 2", err, provider.getCount())
	}
}

func TestCancelledCommandReturnsAnError(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	provider := gogpupodguard.NewSimulated()
	code, err := gogpupodguard.NewGuard(provider, openTestJournal(t)).Run(ctx, busyCommand(), nil, nil)
	if code != 1 || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("code=%d err=%v; want 1 and the cancellation", code, err)
	}
	if own := ownPods(t, provider); len(own) != 0 {
		t.Fatalf("own pods = %v, want none", own)
	}
}

func TestRunWithoutALimitWarns(t *testing.T) {
	for name, tc := range map[string]struct {
		flags []string
		warns bool
	}{
		"no limit":    {nil, true},
		"hourly only": {[]string{"--max-hourly-usd", "100"}, true},
		"usd":         {[]string{"--max-usd", "1"}, false},
		"minutes":     {[]string{"--max-minutes", "5"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			var out, errBuf bytes.Buffer
			args := append([]string{"run", "--journal", filepath.Join(t.TempDir(), "j.jsonl")}, tc.flags...)
			args = append(args, append([]string{"--"}, exitCommand(0)...)...)
			if code := gogpupodguard.Run(context.Background(), args, &out, &errBuf); code != 0 {
				t.Fatalf("code=%d stderr=%q; want 0", code, errBuf.String())
			}
			if got := strings.Contains(errBuf.String(), "warning: no --max-usd"); got != tc.warns {
				t.Fatalf("stderr=%q; want a warning: %v", errBuf.String(), tc.warns)
			}
		})
	}
}
