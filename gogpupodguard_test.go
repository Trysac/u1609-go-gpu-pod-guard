package gogpupodguard_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Trysac/u1609-go-gpu-pod-guard"
)

type fakeClock struct{}

func (fakeClock) Now() time.Time { return time.Unix(0, 0) }
func (fakeClock) After(d time.Duration) <-chan time.Time {
	ch := make(chan time.Time)
	close(ch)
	return ch
}

func openTestJournal(t *testing.T) *gogpupodguard.Journal {
	t.Helper()
	path := filepath.Join(t.TempDir(), "journal.jsonl")
	j, err := gogpupodguard.OpenJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { j.Close() })
	return j
}

func exitCommand(code int) []string {
	if runtime.GOOS == "windows" {
		return []string{"cmd", "/c", fmt.Sprintf("exit %d", code)}
	}
	return []string{"sh", "-c", fmt.Sprintf("exit %d", code)}
}

// readyFileEnv names the environment variable that holds the marker path the
// readiness test checks, so the path is never spliced into a shell command.
const readyFileEnv = "PODGUARD_READY_FILE"

// TestHelperProcess is not a real test: requireFileCommand runs it as a child
// process, so no shell quoting is needed to check that a file exists.
func TestHelperProcess(t *testing.T) {
	if os.Getenv(helperProcessEnv) != "1" {
		return
	}
	if _, err := os.Stat(os.Getenv(readyFileEnv)); err != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

// helperProcessEnv marks the child process started by requireFileCommand.
const helperProcessEnv = "PODGUARD_HELPER_PROCESS"

// requireFileCommand returns a command that exits 0 only when the file named
// by readyFileEnv exists.
func requireFileCommand() []string {
	return []string{os.Args[0], "-test.run=^TestHelperProcess$"}
}

// busyCommand returns a command that runs until it is killed.
func busyCommand() []string {
	if runtime.GOOS == "windows" {
		return []string{"cmd", "/c", "ping -n 60 127.0.0.1 > NUL"}
	}
	return []string{"sh", "-c", "while true; do :; done"}
}

func runGuardForTest(t *testing.T, provider gogpupodguard.Provider, journal *gogpupodguard.Journal, maxUSD float64, maxMinutes time.Duration, maxHourly float64, command []string) (int, error) {
	t.Helper()
	g := gogpupodguard.NewGuard(provider, journal)
	g.Clock = fakeClock{}
	g.MaxUSD = maxUSD
	g.MaxMinutes = maxMinutes
	g.MaxHourlyUSD = maxHourly
	var out, errBuf bytes.Buffer
	code, err := g.Run(context.Background(), command, &out, &errBuf)
	return code, err
}

func TestNewTagFormat(t *testing.T) {
	// Indirectly through guard.Run with a journal.
	provider := gogpupodguard.NewSimulated()
	journal := openTestJournal(t)
	code, err := runGuardForTest(t, provider, journal, 0, 0, 0, exitCommand(0))
	if err != nil || code != 0 {
		t.Fatalf("run returned %d, %v; want 0, nil", code, err)
	}
	intents, err := journal.IntentTags(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(intents) != 1 {
		t.Fatalf("intents = %v, want exactly one", intents)
	}
	for tag := range intents {
		if !strings.HasPrefix(tag, "podguard-") || len(tag) != len("podguard-")+16 {
			t.Fatalf("tag %q does not match podguard-<16 hex>", tag)
		}
	}
}

func TestForeignPodsAreNeverTouched(t *testing.T) {
	provider := gogpupodguard.NewSimulated()
	ctx := context.Background()
	foreign, err := provider.Create(ctx, "foreign-pod")
	if err != nil {
		t.Fatal(err)
	}
	ownTag := "podguard-abcdef0123456789"
	own, err := provider.Create(ctx, ownTag)
	if err != nil {
		t.Fatal(err)
	}
	journal := openTestJournal(t)
	if err := journal.Intent(ownTag); err != nil {
		t.Fatal(err)
	}
	if err := gogpupodguard.Recover(ctx, provider, journal); err != nil {
		t.Fatal(err)
	}
	pods, err := provider.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(pods) != 1 || pods[0].ID != foreign.ID {
		t.Fatalf("pods = %v, want only foreign pod %s", pods, foreign.ID)
	}
	if own.ID == foreign.ID {
		t.Fatal("own pod id equals foreign id")
	}
}

// delayedReadyProvider wraps Simulated so that Get reports a pod as not ready
// for the first few calls, as a real provider does while a pod is starting.
// It writes readyFile when it reports readiness, so the command can check that
// it started only after the pod became ready.
type delayedReadyProvider struct {
	*gogpupodguard.Simulated
	mu        sync.Mutex
	notReady  int
	gets      int
	readyFile string
}

func (p *delayedReadyProvider) Get(ctx context.Context, id string) (gogpupodguard.Pod, error) {
	pod, err := p.Simulated.Get(ctx, id)
	if err != nil {
		return pod, err
	}
	p.mu.Lock()
	p.gets++
	gets := p.gets
	p.mu.Unlock()
	if gets <= p.notReady {
		pod.Ready = false
		return pod, nil
	}
	if err := os.WriteFile(p.readyFile, []byte("ready"), 0o644); err != nil {
		return pod, err
	}
	pod.Ready = true
	return pod, nil
}

func (p *delayedReadyProvider) getCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.gets
}

func TestWaitsForPodReady(t *testing.T) {
	provider := &delayedReadyProvider{
		Simulated: gogpupodguard.NewSimulated(),
		notReady:  2,
		readyFile: filepath.Join(t.TempDir(), "ready"),
	}
	// The command reads the marker path from the environment, so the path is
	// never spliced into a shell command line.
	t.Setenv(readyFileEnv, provider.readyFile)
	t.Setenv(helperProcessEnv, "1")
	journal := openTestJournal(t)
	// The command succeeds only when readiness was reported before it started.
	code, err := runGuardForTest(t, provider, journal, 0, 0, 0, requireFileCommand())
	if err != nil || code != 0 {
		t.Fatalf("run returned %d, %v; want 0, nil", code, err)
	}
	if got := provider.getCount(); got != 3 {
		t.Fatalf("Get calls = %d, want 3 (two not ready, then ready)", got)
	}
	pods, listErr := provider.List(context.Background())
	if listErr != nil {
		t.Fatal(listErr)
	}
	if len(pods) != 0 {
		t.Fatalf("pods = %v, want none after the run", pods)
	}
}

func TestCrashAtEveryStepIsRecovered(t *testing.T) {
	steps := []struct {
		step string
		// leavesPod is true when the crash happens while a pod still exists,
		// so that Recover has something to delete.
		leavesPod bool
	}{
		{"before Create", false},
		{"after Create", true},
		{"before Get", true},
		{"after Get", true},
		{"before Delete", true},
		{"after Delete", false},
	}
	for _, tc := range steps {
		t.Run(tc.step, func(t *testing.T) {
			provider := gogpupodguard.NewSimulated()
			ctx := context.Background()
			foreign, err := provider.Create(ctx, "foreign-pod")
			if err != nil {
				t.Fatal(err)
			}
			journal := openTestJournal(t)
			provider.Fail = func(current string) error {
				if current == tc.step {
					return gogpupodguard.CrashError{}
				}
				return nil
			}
			code, runErr := runGuardForTest(t, provider, journal, 0, 0, 0, exitCommand(0))
			var crash gogpupodguard.CrashError
			if !errors.As(runErr, &crash) {
				t.Fatalf("Run returned %d, %v; want a CrashError", code, runErr)
			}
			if code != 0 {
				t.Fatalf("Run code = %d, want 0", code)
			}
			provider.Fail = nil

			intents, err := journal.IntentTags(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if len(intents) != 1 {
				t.Fatalf("intents = %v, want exactly one", intents)
			}

			pods, err := provider.List(ctx)
			if err != nil {
				t.Fatal(err)
			}
			own := 0
			for _, p := range pods {
				if strings.HasPrefix(p.Name, "podguard-") {
					own++
					if !intents[p.Name] {
						t.Fatalf("pod %s runs under tag %s that is not in the journal", p.ID, p.Name)
					}
				}
			}
			if tc.leavesPod && own != 1 {
				t.Fatalf("own pods left by the crash = %d, want 1 (pods %v)", own, pods)
			}
			if !tc.leavesPod && own != 0 {
				t.Fatalf("own pods left by the crash = %d, want 0 (pods %v)", own, pods)
			}
			if len(pods) != own+1 {
				t.Fatalf("pods = %v, want the own pod plus the foreign pod", pods)
			}

			if err := gogpupodguard.Recover(ctx, provider, journal); err != nil {
				t.Fatalf("Recover: %v", err)
			}
			pods, err = provider.List(ctx)
			if err != nil {
				t.Fatal(err)
			}
			for _, p := range pods {
				if strings.HasPrefix(p.Name, "podguard-") {
					t.Fatalf("own pod %s remains after recovery", p.Name)
				}
			}
			if len(pods) != 1 || pods[0].ID != foreign.ID {
				t.Fatalf("pods = %v, want only foreign pod", pods)
			}
		})
	}
}

func TestLostCreateAnswerIsRecovered(t *testing.T) {
	provider := gogpupodguard.NewSimulated()
	ctx := context.Background()
	foreign, err := provider.Create(ctx, "foreign-pod")
	if err != nil {
		t.Fatal(err)
	}
	journal := openTestJournal(t)
	provider.Fail = func(step string) error {
		if step == "after Create" {
			return errors.New("lost answer")
		}
		if step == "before List" {
			return errors.New("list unavailable")
		}
		return nil
	}
	code, err := runGuardForTest(t, provider, journal, 0, 0, 0, exitCommand(0))
	if code != 0 || err == nil {
		t.Fatalf("run returned %d, %v; want 0, non-nil", code, err)
	}
	if !strings.Contains(err.Error(), "run recover") {
		t.Fatalf("error %q does not tell the caller to run recover", err)
	}
	provider.Fail = nil
	pods, err := provider.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ownTag := ""
	for _, p := range pods {
		if strings.HasPrefix(p.Name, "podguard-") {
			ownTag = p.Name
		}
	}
	if ownTag == "" {
		t.Fatal("own pod not found after lost create answer")
	}
	if err := gogpupodguard.Recover(ctx, provider, journal); err != nil {
		t.Fatal(err)
	}
	pods, err = provider.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(pods) != 1 || pods[0].ID != foreign.ID {
		t.Fatalf("pods = %v, want only foreign pod", pods)
	}
}

// failingGetProvider reports the pod as gone while waiting for readiness.
type failingGetProvider struct {
	*gogpupodguard.Simulated
}

func (p *failingGetProvider) Get(ctx context.Context, id string) (gogpupodguard.Pod, error) {
	return gogpupodguard.Pod{}, errors.New("pod disappeared")
}

func TestExitCodes(t *testing.T) {
	t.Run("no command", func(t *testing.T) {
		provider := gogpupodguard.NewSimulated()
		journal := openTestJournal(t)
		code, err := runGuardForTest(t, provider, journal, 0, 0, 0, nil)
		if code != 0 || err == nil {
			t.Fatalf("code=%d err=%v; want 0 and an error", code, err)
		}
	})
	t.Run("nil journal and default clock", func(t *testing.T) {
		provider := gogpupodguard.NewSimulated()
		g := gogpupodguard.NewGuard(provider, nil)
		g.Clock = nil
		var out, errBuf bytes.Buffer
		if code, err := g.Run(context.Background(), exitCommand(0), &out, &errBuf); code != 0 || err != nil {
			t.Fatalf("code=%d err=%v; want 0, nil", code, err)
		}
		pods, listErr := provider.List(context.Background())
		if listErr != nil {
			t.Fatal(listErr)
		}
		if len(pods) != 0 {
			t.Fatalf("pods = %v, want none", pods)
		}
	})
	t.Run("wait for readiness fails", func(t *testing.T) {
		provider := &failingGetProvider{Simulated: gogpupodguard.NewSimulated()}
		journal := openTestJournal(t)
		code, err := runGuardForTest(t, provider, journal, 0, 0, 0, exitCommand(0))
		if code == 0 || err == nil {
			t.Fatalf("code=%d err=%v; want a non-zero code and an error", code, err)
		}
		if errors.Is(err, gogpupodguard.ErrLimitReached) {
			t.Fatalf("err = %v; a failed readiness check is not a limit", err)
		}
		pods, listErr := provider.List(context.Background())
		if listErr != nil {
			t.Fatal(listErr)
		}
		if len(pods) != 0 {
			t.Fatalf("pods = %v, want none after a failed readiness check", pods)
		}
	})
	t.Run("limit reached while waiting for readiness", func(t *testing.T) {
		provider := &delayedReadyProvider{
			Simulated: gogpupodguard.NewSimulated(),
			notReady:  1 << 20,
			readyFile: filepath.Join(t.TempDir(), "ready"),
		}
		journal := openTestJournal(t)
		g := gogpupodguard.NewGuard(provider, journal)
		g.PollInterval = 10 * time.Millisecond
		// A pod at $1/h spends $0.0001 in about 0.36 s.
		g.MaxUSD = 0.0001
		var out, errBuf bytes.Buffer
		code, err := g.Run(context.Background(), exitCommand(0), &out, &errBuf)
		if code != 3 || !errors.Is(err, gogpupodguard.ErrLimitReached) {
			t.Fatalf("code=%d err=%v; want 3, ErrLimitReached", code, err)
		}
		pods, listErr := provider.List(context.Background())
		if listErr != nil {
			t.Fatal(listErr)
		}
		if len(pods) != 0 {
			t.Fatalf("pods = %v, want none after the limit", pods)
		}
	})
	t.Run("real clock limit stops the command", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("busy shell command is unix only")
		}
		provider := gogpupodguard.NewSimulated()
		journal := openTestJournal(t)
		g := gogpupodguard.NewGuard(provider, journal)
		g.MaxUSD = 0.0001
		var out, errBuf bytes.Buffer
		code, err := g.Run(context.Background(), busyCommand(), &out, &errBuf)
		if code != 3 || !errors.Is(err, gogpupodguard.ErrLimitReached) {
			t.Fatalf("code=%d err=%v; want 3, ErrLimitReached", code, err)
		}
		pods, listErr := provider.List(context.Background())
		if listErr != nil {
			t.Fatal(listErr)
		}
		if len(pods) != 0 {
			t.Fatalf("pods = %v, want none after the limit", pods)
		}
	})
	t.Run("success", func(t *testing.T) {
		provider := gogpupodguard.NewSimulated()
		journal := openTestJournal(t)
		code, err := runGuardForTest(t, provider, journal, 0, 0, 0, exitCommand(0))
		if code != 0 || err != nil {
			t.Fatalf("code=%d err=%v; want 0, nil", code, err)
		}
	})
	t.Run("command failure exit code", func(t *testing.T) {
		provider := gogpupodguard.NewSimulated()
		journal := openTestJournal(t)
		code, err := runGuardForTest(t, provider, journal, 0, 0, 0, exitCommand(5))
		if code != 5 || err != nil {
			t.Fatalf("code=%d err=%v; want 5, nil", code, err)
		}
	})
	t.Run("command cannot start", func(t *testing.T) {
		provider := gogpupodguard.NewSimulated()
		journal := openTestJournal(t)
		missing := filepath.Join(t.TempDir(), "no-such-command")
		code, err := runGuardForTest(t, provider, journal, 0, 0, 0, []string{missing})
		if code == 0 || err == nil {
			t.Fatalf("code=%d err=%v; want a non-zero code and an error", code, err)
		}
		pods, listErr := provider.List(context.Background())
		if listErr != nil {
			t.Fatal(listErr)
		}
		if len(pods) != 0 {
			t.Fatalf("pods = %v, want none after a command that never ran", pods)
		}
	})
	t.Run("limit reached", func(t *testing.T) {
		provider := gogpupodguard.NewSimulated()
		journal := openTestJournal(t)
		code, err := runGuardForTest(t, provider, journal, 0, time.Minute, 0, exitCommand(0))
		if code != 3 || !errors.Is(err, gogpupodguard.ErrLimitReached) {
			t.Fatalf("code=%d err=%v; want 3, ErrLimitReached", code, err)
		}
	})
	t.Run("spending limit", func(t *testing.T) {
		provider := gogpupodguard.NewSimulated()
		journal := openTestJournal(t)
		code, err := runGuardForTest(t, provider, journal, 1.0, 0, 0, exitCommand(0))
		if code != 3 || !errors.Is(err, gogpupodguard.ErrLimitReached) {
			t.Fatalf("code=%d err=%v; want 3, ErrLimitReached", code, err)
		}
	})
	t.Run("hourly price refused", func(t *testing.T) {
		provider := gogpupodguard.NewSimulated()
		journal := openTestJournal(t)
		code, err := runGuardForTest(t, provider, journal, 0, 0, 0.5, exitCommand(0))
		if code != 3 || !errors.Is(err, gogpupodguard.ErrLimitReached) {
			t.Fatalf("code=%d err=%v; want 3, ErrLimitReached", code, err)
		}
		pods, listErr := provider.List(context.Background())
		if listErr != nil {
			t.Fatal(listErr)
		}
		if len(pods) != 0 {
			t.Fatalf("pods = %v, want none after refused price", pods)
		}
	})
	t.Run("caller cancels context", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("busy shell command is unix only")
		}
		provider := gogpupodguard.NewSimulated()
		journal := openTestJournal(t)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			time.Sleep(200 * time.Millisecond)
			cancel()
		}()
		g := gogpupodguard.NewGuard(provider, journal)
		g.Clock = fakeClock{}
		var out, errBuf bytes.Buffer
		code, err := g.Run(ctx, busyCommand(), &out, &errBuf)
		<-done
		if code == 3 || errors.Is(err, gogpupodguard.ErrLimitReached) {
			t.Fatalf("code=%d err=%v; a cancelled caller is not a limit", code, err)
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("code=%d err=%v; want a wrapped context.Canceled", code, err)
		}
		pods, listErr := provider.List(context.Background())
		if listErr != nil {
			t.Fatal(listErr)
		}
		if len(pods) != 0 {
			t.Fatalf("pods = %v, want none after cancellation", pods)
		}
	})
	t.Run("delete retry succeeds", func(t *testing.T) {
		provider := gogpupodguard.NewSimulated()
		attempts := 0
		provider.Fail = func(step string) error {
			if step == "before Delete" {
				attempts++
				if attempts == 1 {
					return errors.New("temporary delete failure")
				}
			}
			return nil
		}
		journal := openTestJournal(t)
		code, err := runGuardForTest(t, provider, journal, 0, 0, 0, exitCommand(0))
		if code != 0 || err != nil {
			t.Fatalf("code=%d err=%v; want 0, nil", code, err)
		}
		pods, listErr := provider.List(context.Background())
		if listErr != nil {
			t.Fatal(listErr)
		}
		if len(pods) != 0 {
			t.Fatalf("pods = %v, want none after retried delete", pods)
		}
	})
	t.Run("delete failure", func(t *testing.T) {
		provider := gogpupodguard.NewSimulated()
		provider.Fail = func(step string) error {
			if step == "before Delete" {
				return errors.New("delete failed")
			}
			return nil
		}
		journal := openTestJournal(t)
		var out, errBuf bytes.Buffer
		g := gogpupodguard.NewGuard(provider, journal)
		g.Clock = fakeClock{}
		code, err := g.Run(context.Background(), exitCommand(0), &out, &errBuf)
		if code != 4 || err == nil {
			t.Fatalf("code=%d err=%v; want 4, non-nil", code, err)
		}
		if !strings.Contains(err.Error(), "delete pod") {
			t.Fatalf("error %q does not mention delete pod", err)
		}
		pods, listErr := provider.List(context.Background())
		if listErr != nil {
			t.Fatal(listErr)
		}
		if len(pods) != 1 {
			t.Fatalf("pods = %v, want the undeletable pod to carry its id on standard error", pods)
		}
	})
}

func TestRunPodRecordedAnswers(t *testing.T) {
	var createMethod, createPath, createBody string
	var deleteMethod, deletePath string
	mux := http.NewServeMux()
	mux.HandleFunc("/pods", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			createMethod, createPath = r.Method, r.URL.Path
			data, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read create request: %v", err)
			}
			createBody = string(data)
			serveFile(t, w, "testdata/runpod_create_response.json")
		case http.MethodGet:
			serveFile(t, w, "testdata/runpod_list_response.json")
		default:
			http.NotFound(w, r)
		}
	})
	mux.HandleFunc("/pods/pod-1", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			serveFile(t, w, "testdata/runpod_get_response.json")
		case http.MethodDelete:
			deleteMethod, deletePath = r.Method, r.URL.Path
			serveFile(t, w, "testdata/runpod_delete_response.json")
		default:
			http.NotFound(w, r)
		}
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	rp := gogpupodguard.NewRunPod(server.URL, "secret-key")
	rp.Template = gogpupodguard.RunPodPodTemplate{GPUTypeID: "gpu-type-1", ImageName: "image:latest"}
	ctx := context.Background()
	pod, err := rp.Create(ctx, "test-pod")
	if err != nil {
		t.Fatal(err)
	}
	if pod.ID != "pod-1" || pod.Name != "test-pod" || pod.HourlyUSD != 1.5 || pod.Ready {
		t.Fatalf("unexpected pod from create: %+v", pod)
	}
	if createMethod != http.MethodPost || createPath != "/pods" {
		t.Fatalf("create request = %s %s, want POST /pods", createMethod, createPath)
	}
	var sent struct {
		Name       string   `json:"name"`
		ImageName  string   `json:"imageName"`
		GPUTypeIDs []string `json:"gpuTypeIds"`
		GPUCount   int      `json:"gpuCount"`
	}
	if err := json.Unmarshal([]byte(createBody), &sent); err != nil {
		t.Fatalf("create body %q: %v", createBody, err)
	}
	if sent.Name != "test-pod" || sent.ImageName != "image:latest" || sent.GPUCount != 1 ||
		len(sent.GPUTypeIDs) != 1 || sent.GPUTypeIDs[0] != "gpu-type-1" {
		t.Fatalf("create body = %q, want name, imageName, gpuTypeIds array and gpuCount 1", createBody)
	}
	got, err := rp.Get(ctx, "pod-1")
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != "pod-1" || got.HourlyUSD != 1.5 || !got.Ready {
		t.Fatalf("unexpected get: %+v", got)
	}
	list, err := rp.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 {
		t.Fatalf("list len = %d, want 2", len(list))
	}
	if err := rp.Delete(ctx, "pod-1"); err != nil {
		t.Fatal(err)
	}
	if deleteMethod != http.MethodDelete || deletePath != "/pods/pod-1" {
		t.Fatalf("delete request = %s %s, want DELETE /pods/pod-1", deleteMethod, deletePath)
	}
}

func serveFile(t *testing.T, w http.ResponseWriter, path string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func TestCLICommands(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	journal := filepath.Join(tmp, "journal.jsonl")

	t.Run("usage", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		if code := gogpupodguard.Run(ctx, nil, &out, &errBuf); code != 1 {
			t.Fatalf("no args code = %d, want 1", code)
		}
		if code := gogpupodguard.Run(ctx, []string{"bogus"}, &out, &errBuf); code != 1 {
			t.Fatalf("unknown subcommand code = %d, want 1", code)
		}
	})

	t.Run("run missing command", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		code := gogpupodguard.Run(ctx, []string{"run", "--provider", "simulated"}, &out, &errBuf)
		if code != 1 {
			t.Fatalf("code = %d, want 1", code)
		}
	})

	t.Run("run simulated", func(t *testing.T) {
		args := append([]string{
			"run", "--provider", "simulated",
			"--max-usd", "100", "--max-minutes", "100",
			"--max-hourly-usd", "10", "--journal", journal, "--",
		}, exitCommand(0)...)
		var out, errBuf bytes.Buffer
		if code := gogpupodguard.Run(ctx, args, &out, &errBuf); code != 0 {
			t.Fatalf("code = %d, stderr = %q", code, errBuf.String())
		}
	})

	t.Run("run hourly price refused", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		j := filepath.Join(tmp, "hourly.jsonl")
		args := append([]string{
			"run", "--provider", "simulated", "--max-hourly-usd", "0.5",
			"--journal", j, "--",
		}, exitCommand(0)...)
		if code := gogpupodguard.Run(ctx, args, &out, &errBuf); code != 3 {
			t.Fatalf("code = %d, stderr = %q; want 3", code, errBuf.String())
		}
	})

	t.Run("run bad journal path", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		args := append([]string{
			"run", "--provider", "simulated",
			"--journal", filepath.Join(tmp, "missing", "journal.jsonl"), "--",
		}, exitCommand(0)...)
		if code := gogpupodguard.Run(ctx, args, &out, &errBuf); code != 1 {
			t.Fatalf("code = %d, want 1", code)
		}
	})

	t.Run("run unreachable command", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		j := filepath.Join(tmp, "unreachable.jsonl")
		args := []string{
			"run", "--provider", "simulated", "--journal", j, "--",
			filepath.Join(tmp, "no-such-command"),
		}
		if code := gogpupodguard.Run(ctx, args, &out, &errBuf); code != 1 {
			t.Fatalf("code = %d, stderr = %q; want 1", code, errBuf.String())
		}
	})

	t.Run("list and cost text", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		if code := gogpupodguard.Run(ctx, []string{"list", "--provider", "simulated"}, &out, &errBuf); code != 0 {
			t.Fatalf("list code = %d, stderr = %q", code, errBuf.String())
		}
		out.Reset()
		if code := gogpupodguard.Run(ctx, []string{"cost", "--provider", "simulated"}, &out, &errBuf); code != 0 {
			t.Fatalf("cost code = %d, stderr = %q", code, errBuf.String())
		}
		if !strings.Contains(out.String(), "total hourly cost") {
			t.Fatalf("cost output = %q", out.String())
		}
	})

	t.Run("list and cost json", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		if code := gogpupodguard.Run(ctx, []string{"list", "--provider", "simulated", "--json"}, &out, &errBuf); code != 0 {
			t.Fatalf("list code = %d, stderr = %q", code, errBuf.String())
		}
		var pods []gogpupodguard.Pod
		if err := json.Unmarshal(out.Bytes(), &pods); err != nil {
			t.Fatalf("list json: %v (%q)", err, out.String())
		}
		out.Reset()
		if code := gogpupodguard.Run(ctx, []string{"cost", "--provider", "simulated", "--json"}, &out, &errBuf); code != 0 {
			t.Fatalf("cost code = %d, stderr = %q", code, errBuf.String())
		}
		var cost struct {
			TotalHourlyUSD float64 `json:"total_hourly_usd"`
			PodCount       int     `json:"pod_count"`
		}
		if err := json.Unmarshal(out.Bytes(), &cost); err != nil {
			t.Fatalf("cost json: %v (%q)", err, out.String())
		}
	})

	t.Run("recover", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		code := gogpupodguard.Run(ctx, []string{"recover", "--provider", "simulated", "--journal", journal}, &out, &errBuf)
		if code != 0 {
			t.Fatalf("recover code = %d, stderr = %q", code, errBuf.String())
		}
	})

	t.Run("unknown provider", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		if code := gogpupodguard.Run(ctx, []string{"list", "--provider", "nope"}, &out, &errBuf); code != 1 {
			t.Fatalf("code = %d, want 1", code)
		}
	})

	t.Run("runpod missing key", func(t *testing.T) {
		t.Setenv("RUNPOD_API_KEY", "")
		var out, errBuf bytes.Buffer
		if code := gogpupodguard.Run(ctx, []string{"list", "--provider", "runpod"}, &out, &errBuf); code != 1 {
			t.Fatalf("code = %d, want 1", code)
		}
	})

	t.Run("runpod list local", func(t *testing.T) {
		t.Setenv("RUNPOD_API_KEY", "test-key")
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/pods" {
				t.Errorf("path = %q, want /pods", r.URL.Path)
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `[]`)
		}))
		defer server.Close()
		var out, errBuf bytes.Buffer
		code := gogpupodguard.Run(ctx, []string{"list", "--provider", "runpod", "--base-url", server.URL, "--json"}, &out, &errBuf)
		if code != 0 {
			t.Fatalf("code = %d, stderr = %q", code, errBuf.String())
		}
	})

	t.Run("runpod run missing template", func(t *testing.T) {
		t.Setenv("RUNPOD_API_KEY", "test-key")
		var out, errBuf bytes.Buffer
		args := append([]string{"run", "--provider", "runpod", "--"}, exitCommand(0)...)
		if code := gogpupodguard.Run(ctx, args, &out, &errBuf); code != 1 {
			t.Fatalf("code = %d, want 1", code)
		}
	})

	t.Run("run provider failure is not a success", func(t *testing.T) {
		t.Setenv("RUNPOD_API_KEY", "test-key")
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer server.Close()
		var out, errBuf bytes.Buffer
		args := append([]string{
			"run", "--provider", "runpod", "--base-url", server.URL,
			"--gpu-type-id", "gpu", "--image-name", "img",
			"--journal", filepath.Join(tmp, "runpod.jsonl"), "--",
		}, exitCommand(0)...)
		if code := gogpupodguard.Run(ctx, args, &out, &errBuf); code != 1 {
			t.Fatalf("code = %d, stderr = %q; want 1", code, errBuf.String())
		}
	})
}

// failingWriter fails every write, to cover the output error paths.
type failingWriter struct{}

func (failingWriter) Write(p []byte) (int, error) { return 0, errors.New("write failed") }

func TestCLIOutputErrors(t *testing.T) {
	ctx := context.Background()
	cases := [][]string{
		{"list", "--provider", "simulated"},
		{"list", "--provider", "simulated", "--json"},
		{"cost", "--provider", "simulated"},
		{"cost", "--provider", "simulated", "--json"},
	}
	for _, args := range cases {
		var errBuf bytes.Buffer
		if code := gogpupodguard.Run(ctx, args, failingWriter{}, &errBuf); code != 1 {
			t.Fatalf("args %v: code = %d, want 1", args, code)
		}
	}
}

func TestErrorPaths(t *testing.T) {
	ctx := context.Background()

	t.Run("simulated canceled context", func(t *testing.T) {
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		p := gogpupodguard.NewSimulated()
		if _, err := p.Create(canceled, "x"); err == nil {
			t.Fatal("Create: expected error")
		}
		if _, err := p.List(canceled); err == nil {
			t.Fatal("List: expected error")
		}
		if _, err := p.Get(canceled, "id"); err == nil {
			t.Fatal("Get: expected error")
		}
		if err := p.Delete(canceled, "id"); err == nil {
			t.Fatal("Delete: expected error")
		}
	})

	t.Run("recover list error", func(t *testing.T) {
		p := gogpupodguard.NewSimulated()
		p.Fail = func(step string) error {
			if step == "before List" {
				return errors.New("list failed")
			}
			return nil
		}
		journal := openTestJournal(t)
		if err := gogpupodguard.Recover(ctx, p, journal); err == nil {
			t.Fatal("Recover: expected error")
		}
	})

	t.Run("recover delete error", func(t *testing.T) {
		p := gogpupodguard.NewSimulated()
		if _, err := p.Create(ctx, "podguard-0123456789abcdef"); err != nil {
			t.Fatal(err)
		}
		journal := openTestJournal(t)
		if err := journal.Intent("podguard-0123456789abcdef"); err != nil {
			t.Fatal(err)
		}
		p.Fail = func(step string) error {
			if step == "before Delete" {
				return errors.New("delete failed")
			}
			return nil
		}
		if err := gogpupodguard.Recover(ctx, p, journal); err == nil {
			t.Fatal("Recover: expected delete error")
		}
	})

	t.Run("runpod template missing", func(t *testing.T) {
		rp := gogpupodguard.NewRunPod("http://127.0.0.1:1", "key")
		if _, err := rp.Create(ctx, "x"); err == nil {
			t.Fatal("Create: expected error")
		}
	})

	t.Run("runpod decode and request errors", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, "not-json")
		}))
		defer server.Close()
		rp := gogpupodguard.NewRunPod(server.URL, "key")
		rp.Template = gogpupodguard.RunPodPodTemplate{GPUTypeID: "gpu", ImageName: "img"}
		if _, err := rp.Create(ctx, "x"); err == nil {
			t.Fatal("Create: expected decode error")
		}
		if _, err := rp.Get(ctx, "pod-1"); err == nil {
			t.Fatal("Get: expected decode error")
		}
		if _, err := rp.List(ctx); err == nil {
			t.Fatal("List: expected decode error")
		}
		bad := gogpupodguard.NewRunPod("://bad", "key")
		if _, err := bad.List(ctx); err == nil {
			t.Fatal("List: expected request error")
		}
	})

	t.Run("corrupt journal", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "corrupt.jsonl")
		if err := os.WriteFile(path, []byte("not json\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		j, err := gogpupodguard.OpenJournal(path)
		if err != nil {
			t.Fatal(err)
		}
		defer j.Close()
		if _, err := j.IntentTags(ctx); err == nil {
			t.Fatal("IntentTags: expected decode error")
		}
	})

	t.Run("journal closed", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "journal.jsonl")
		j, err := gogpupodguard.OpenJournal(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := j.Close(); err != nil {
			t.Fatal(err)
		}
		if err := j.Intent("podguard-0123456789abcdef"); err == nil {
			t.Fatal("Intent: expected error on a closed journal")
		}
		if _, err := j.IntentTags(ctx); err == nil {
			t.Fatal("IntentTags: expected error on a closed journal")
		}
		if err := j.Close(); err != nil {
			t.Fatalf("second Close: %v", err)
		}
	})

	t.Run("cli errors", func(t *testing.T) {
		t.Setenv("RUNPOD_API_KEY", "test-key")
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer server.Close()
		existing := filepath.Join(t.TempDir(), "r.jsonl")
		if err := os.WriteFile(existing, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		var out, errBuf bytes.Buffer
		cases := [][]string{
			{"run", "--does-not-exist"},
			{"recover", "--does-not-exist"},
			{"cost", "--does-not-exist"},
			{"list", "--provider", "simulated", "--does-not-exist"},
			{"list", "--provider", "runpod", "--base-url", server.URL},
			{"cost", "--provider", "runpod", "--base-url", server.URL},
			{"recover", "--provider", "simulated", "--journal", filepath.Join(t.TempDir(), "missing", "j.jsonl")},
			{"recover", "--provider", "runpod", "--base-url", server.URL, "--journal", existing},
		}
		for _, args := range cases {
			if code := gogpupodguard.Run(ctx, args, &out, &errBuf); code != 1 {
				t.Fatalf("args %v: code = %d, want 1", args, code)
			}
		}
	})
}

func TestAcceptanceCommandLines(t *testing.T) {
	documented := []string{
		"podguard run --max-usd N --max-minutes T -- <command>",
		"podguard recover",
		"podguard list",
		"podguard cost",
	}
	var out, errBuf bytes.Buffer
	if code := gogpupodguard.Run(context.Background(), nil, &out, &errBuf); code != 1 {
		t.Fatalf("usage code = %d, want 1", code)
	}
	usage := errBuf.String()
	for _, line := range documented {
		words, err := splitCommandLine(line)
		if err != nil {
			t.Fatalf("command line %q: %v", line, err)
		}
		if len(words) < 2 || words[0] != "podguard" {
			t.Fatalf("command line %q is not a podguard command", line)
		}
		if !strings.Contains(usage, words[1]) || !strings.Contains(usage, "podguard") {
			t.Fatalf("usage %q does not mention subcommand %q from %q", usage, words[1], line)
		}
	}
}

func buildCLI(t *testing.T) string {
	t.Helper()
	name := "podguard"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	bin := filepath.Join(t.TempDir(), name)
	build := exec.Command("go", "build", "-o", bin, "./cmd/podguard")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build failed: %v\n%s", err, out)
	}
	return bin
}

func TestCLIProcess(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping process test in short mode")
	}
	bin := buildCLI(t)
	tmp := t.TempDir()
	journal := filepath.Join(tmp, "journal.jsonl")
	args := append([]string{"run", "--provider", "simulated", "--max-minutes", "100", "--journal", journal, "--"}, exitCommand(9)...)
	cmd := exec.Command(bin, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err == nil {
		t.Fatal("expected exit code 9")
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("expected exit error, got %v", err)
	}
	if exitErr.ExitCode() != 9 {
		t.Fatalf("exit code = %d, want 9", exitErr.ExitCode())
	}
	if stderr.Len() != 0 {
		t.Fatalf("stderr should be empty, got %q", stderr.String())
	}
}

func TestCLIProcessSignalDeletesPod(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP} {
		t.Run(sig.String(), func(t *testing.T) { requireSignalDeletesPod(t, sig) })
	}
}

func requireSignalDeletesPod(t *testing.T, sig os.Signal) {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping process test in short mode")
	}
	if runtime.GOOS == "windows" {
		t.Skip("sending a signal to a child process is not portable to Windows")
	}
	bin := buildCLI(t)
	dir := t.TempDir()
	journal := filepath.Join(dir, "signal.jsonl")
	args := append([]string{
		"run", "--provider", "simulated", "--max-minutes", "100",
		"--journal", journal, "--",
	}, busyCommand()...)
	cmd := exec.Command(bin, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		data, err := os.ReadFile(journal)
		if err == nil && strings.Contains(string(data), `"op":"created"`) {
			break
		}
		if time.Now().After(deadline) {
			_ = cmd.Process.Kill()
			t.Fatalf("journal never recorded a created pod; stderr: %s", stderr.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := cmd.Process.Signal(sig); err != nil {
		_ = cmd.Process.Kill()
		t.Fatalf("signal: %v", err)
	}
	wait := make(chan error, 1)
	go func() { wait <- cmd.Wait() }()
	select {
	case <-wait:
	case <-time.After(30 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("podguard did not exit after the signal")
	}
	data, err := os.ReadFile(journal)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"op":"deleted"`) {
		t.Fatalf("journal has no deleted entry after the signal:\n%s", data)
	}
}

// splitCommandLine splits a README command line into words, honouring single
// and double quotes.
func splitCommandLine(line string) ([]string, error) {
	var args []string
	var word strings.Builder
	inWord := false
	var quote rune
	for _, r := range line {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
				continue
			}
			word.WriteRune(r)
		case r == '\'' || r == '"':
			quote = r
			inWord = true
		case r == ' ' || r == '\t':
			if inWord {
				args = append(args, word.String())
				word.Reset()
				inWord = false
			}
		default:
			word.WriteRune(r)
			inWord = true
		}
	}
	if quote != 0 {
		return nil, fmt.Errorf("unterminated quote in %q", line)
	}
	if inWord {
		args = append(args, word.String())
	}
	return args, nil
}

// readmeCommands returns the argument lists of every `podguard ...` line in
// the README. Lines that mention runpod are skipped: they need an account and
// the README says the adapter was never run against one.
func readmeCommands(t *testing.T) [][]string {
	t.Helper()
	data, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatal(err)
	}
	var cmds [][]string
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "podguard ") {
			continue
		}
		if strings.Contains(strings.ToLower(line), "runpod") {
			continue
		}
		words, splitErr := splitCommandLine(line)
		if splitErr != nil {
			t.Fatalf("README line %q: %v", line, splitErr)
		}
		cmds = append(cmds, words[1:])
	}
	if len(cmds) < 5 {
		t.Fatalf("README has %d runnable podguard command lines, want at least 5", len(cmds))
	}
	return cmds
}

func TestReadmeExamples(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping process test in short mode")
	}
	if runtime.GOOS == "windows" {
		t.Skip("the README examples use a POSIX shell")
	}
	bin := buildCLI(t)
	dir := t.TempDir()
	commands := readmeCommands(t)
	sawRun, sawJSON := false, false
	for _, args := range commands {
		cmd := exec.Command(bin, args...)
		cmd.Dir = dir
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("README command %v failed: %v\nstderr: %s", args, err, stderr.String())
		}
		joined := strings.Join(args, " ")
		if strings.Contains(joined, "echo hello") {
			sawRun = true
			if !strings.Contains(stdout.String(), "hello") {
				t.Fatalf("README run example printed %q, want hello", stdout.String())
			}
			journalData, readErr := os.ReadFile(filepath.Join(dir, "podguard.journal"))
			if readErr != nil {
				t.Fatalf("README run example wrote no default journal: %v", readErr)
			}
			if !strings.Contains(string(journalData), `"op":"deleted"`) {
				t.Fatalf("journal after the README run example:\n%s", journalData)
			}
		}
		if strings.Contains(joined, "--json") {
			sawJSON = true
			if !json.Valid(stdout.Bytes()) {
				t.Fatalf("README command %v printed %q, want valid JSON", args, stdout.String())
			}
		}
	}
	if !sawRun {
		t.Fatal("the README no longer shows a runnable 'podguard run' example")
	}
	if !sawJSON {
		t.Fatal("the README no longer shows a '--json' example")
	}
}
