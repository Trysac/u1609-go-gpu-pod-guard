package gogpupodguard_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Trysac/u1609-go-gpu-pod-guard"
)

// The tests in this file run the built podguard program as its own process,
// with a journal on disk, the real clock and the RunPod adapter talking HTTP
// to a server on 127.0.0.1. That server keeps a list of pods and answers in
// the format of the RunPod REST API; the real service is never contacted.

const processTestKey = "process-test-key"

// podServer is the local HTTP server that podguard rents from.
type podServer struct {
	*httptest.Server
	journal string

	mu       sync.Mutex
	pods     map[string]string // name by id
	gets     int
	deleted  []string
	problems []string
}

func newPodServer(t *testing.T, journal string) *podServer {
	t.Helper()
	s := &podServer{journal: journal, pods: map[string]string{"foreign-1": "someone-else"}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /pods", s.create)
	mux.HandleFunc("GET /pods", s.list)
	mux.HandleFunc("GET /pods/{id}", s.get)
	mux.HandleFunc("DELETE /pods/{id}", s.remove)
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer "+processTestKey {
			s.problems = append(s.problems, r.Method+" "+r.URL.Path+" came without the key")
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(s.Close)
	return s
}

// expectJournal notes a problem when the journal on disk does not already hold
// an entry with these fields at the moment a request arrives.
func (s *podServer) expectJournal(op, tag, id string) {
	entries, err := readJournalFile(s.journal)
	if err != nil {
		s.problems = append(s.problems, err.Error())
		return
	}
	if !slices.Contains(entries, journalLine{Op: op, Tag: tag, PodID: id}) {
		s.problems = append(s.problems, fmt.Sprintf("request arrived before the journal had %s %s %s: %v", op, tag, id, entries))
	}
}

func (s *podServer) create(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		s.problems = append(s.problems, err.Error())
	}
	s.expectJournal("intent", body.Name, "")
	s.pods["own-1"] = body.Name
	fmt.Fprintf(w, `{"id":"own-1","name":%q,"costPerHr":1.5,"desiredStatus":"RUNNING"}`, body.Name)
}

func (s *podServer) list(w http.ResponseWriter, _ *http.Request) {
	pods := []map[string]any{}
	for id, name := range s.pods {
		pods = append(pods, map[string]any{"id": id, "name": name, "costPerHr": 1.5, "desiredStatus": "RUNNING"})
	}
	if err := json.NewEncoder(w).Encode(pods); err != nil {
		s.problems = append(s.problems, err.Error())
	}
}

// get answers "still starting" once, so podguard has to wait for the pod.
func (s *podServer) get(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	name, ok := s.pods[id]
	if !ok {
		http.NotFound(w, r)
		return
	}
	s.gets++
	ip := ""
	if s.gets > 1 {
		ip = "127.0.0.1"
	}
	fmt.Fprintf(w, `{"id":%q,"name":%q,"costPerHr":1.5,"desiredStatus":"RUNNING","publicIp":%q}`, id, name, ip)
}

func (s *podServer) remove(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	name, ok := s.pods[id]
	if !ok {
		http.NotFound(w, r)
		return
	}
	s.expectJournal("deleting", name, id)
	delete(s.pods, id)
	s.deleted = append(s.deleted, id)
	w.WriteHeader(http.StatusNoContent)
}

// requireState checks which pods were deleted and that no request broke a rule.
func (s *podServer) requireState(t *testing.T, deleted ...string) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.problems) != 0 {
		t.Fatalf("problems seen by the server: %v", s.problems)
	}
	if !slices.Equal(s.deleted, deleted) {
		t.Fatalf("deleted pods = %v, want %v", s.deleted, deleted)
	}
	if _, ok := s.pods["foreign-1"]; !ok {
		t.Fatal("the pod of someone else is gone")
	}
}

type journalLine struct {
	Op    string `json:"op"`
	Tag   string `json:"tag"`
	PodID string `json:"pod_id"`
}

func readJournalFile(path string) ([]journalLine, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var entries []journalLine
	for _, line := range bytes.Split(bytes.TrimSpace(data), []byte("\n")) {
		var entry journalLine
		if err := json.Unmarshal(line, &entry); err != nil {
			return nil, fmt.Errorf("journal line %q: %w", line, err)
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

func requireOps(t *testing.T, path string, want ...string) {
	t.Helper()
	entries, err := readJournalFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var ops []string
	for _, entry := range entries {
		ops = append(ops, entry.Op)
	}
	if !slices.Equal(ops, want) {
		t.Fatalf("journal operations = %v, want %v", ops, want)
	}
}

const (
	rentedStartedEnv = "PODGUARD_RENTED_STARTED"
	rentedStopEnv    = "PODGUARD_RENTED_STOP"
)

// TestRentedCommand is not a real test: podguard runs it as the command of the
// rented pod. It says that it started, waits for the stop file when one is
// named, and exits with code 7, or with code 8 if it can see the API key.
func TestRentedCommand(t *testing.T) {
	started := os.Getenv(rentedStartedEnv)
	if started == "" {
		return
	}
	if err := os.WriteFile(started, []byte("started"), 0o600); err != nil {
		t.Fatal(err)
	}
	if stop := os.Getenv(rentedStopEnv); stop != "" {
		waitForFile(t, stop)
	}
	if os.Getenv("RUNPOD_API_KEY") != "" {
		os.Exit(8)
	}
	os.Exit(7)
}

func waitForFile(t *testing.T, path string) {
	t.Helper()
	for deadline := time.Now().Add(60 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(path); err == nil {
			return
		}
	}
	t.Fatalf("%s never appeared", path)
}

func podguardCommand(bin string, output *bytes.Buffer, args ...string) *exec.Cmd {
	cmd := exec.Command(bin, args...)
	cmd.Env = append(os.Environ(), "RUNPOD_API_KEY="+processTestKey)
	cmd.Stdout = output
	cmd.Stderr = output
	return cmd
}

// runArgs is `podguard run --max-usd N --max-minutes T -- <command>` with the
// flags that point the RunPod provider at the local server.
func runArgs(server *podServer) []string {
	return []string{
		"run", "--max-usd", "5", "--max-minutes", "10",
		"--provider", "runpod", "--base-url", server.URL, "--journal", server.journal,
		"--gpu-type-id", "gpu-type-1", "--image-name", "image:latest",
		"--", os.Args[0], "-test.run=^TestRentedCommand$",
	}
}

func exitCode(t *testing.T, err error) int {
	t.Helper()
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("podguard did not run: %v", err)
	}
	return exitErr.ExitCode()
}

// TestProcessRunRentsWaitsAndDeletes covers
// `podguard run --max-usd N --max-minutes T -- <command>` from the outside:
// it rents, waits until the pod is ready, runs the command, deletes the pod and
// returns the exit code of the command.
func TestProcessRunRentsWaitsAndDeletes(t *testing.T) {
	bin := buildCLI(t)
	dir := t.TempDir()
	server := newPodServer(t, filepath.Join(dir, "journal.jsonl"))
	started := filepath.Join(dir, "started")
	var output bytes.Buffer
	cmd := podguardCommand(bin, &output, runArgs(server)...)
	cmd.Env = append(cmd.Env, rentedStartedEnv+"="+started)
	if code := exitCode(t, cmd.Run()); code != 7 {
		t.Fatalf("exit code = %d, want 7 from the command; output: %s", code, output.String())
	}
	if _, err := os.Stat(started); err != nil {
		t.Fatalf("the command never ran: %v", err)
	}
	server.requireState(t, "own-1")
	server.mu.Lock()
	gets := server.gets
	server.mu.Unlock()
	if gets < 2 {
		t.Fatalf("podguard asked for the pod %d times, want it to wait until it was ready", gets)
	}
	requireOps(t, server.journal, "intent", "created", "deleting", "deleted")
}

// TestProcessRecoverAfterKill kills podguard while the command runs, so nothing
// can clean up, and then `podguard recover` has to find the pod from the journal
// on disk and delete it, and only it.
func TestProcessRecoverAfterKill(t *testing.T) {
	bin := buildCLI(t)
	dir := t.TempDir()
	server := newPodServer(t, filepath.Join(dir, "journal.jsonl"))
	started, stop := filepath.Join(dir, "started"), filepath.Join(dir, "stop")
	var output bytes.Buffer
	cmd := podguardCommand(bin, &output, runArgs(server)...)
	cmd.Env = append(cmd.Env, rentedStartedEnv+"="+started, rentedStopEnv+"="+stop)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waitForFile(t, started)
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	// The command outlives podguard; the stop file ends it before Wait.
	if err := os.WriteFile(stop, []byte("stop"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err == nil {
		t.Fatal("podguard ended without an error although it was killed")
	}
	server.requireState(t)
	requireOps(t, server.journal, "intent", "created")

	output.Reset()
	recoverCmd := podguardCommand(bin, &output,
		"recover", "--provider", "runpod", "--base-url", server.URL, "--journal", server.journal)
	if code := exitCode(t, recoverCmd.Run()); code != 0 {
		t.Fatalf("podguard recover: exit code = %d, want 0; output: %s", code, output.String())
	}
	server.requireState(t, "own-1")
	requireOps(t, server.journal, "intent", "created", "deleting", "deleted")
}

// TestProcessRecoverNeedsItsJournal gives recover a path that does not exist: it
// must not report a recovery, because it cannot know which pods are its own.
func TestProcessRecoverNeedsItsJournal(t *testing.T) {
	server := newPodServer(t, filepath.Join(t.TempDir(), "mistyped.jsonl"))
	var output bytes.Buffer
	cmd := podguardCommand(buildCLI(t), &output,
		"recover", "--provider", "runpod", "--base-url", server.URL, "--journal", server.journal)
	if code := exitCode(t, cmd.Run()); code != 1 {
		t.Fatalf("exit code = %d, want 1; output: %s", code, output.String())
	}
	if strings.Contains(output.String(), "recovery complete") {
		t.Fatalf("recover claims success without a journal: %s", output.String())
	}
	if _, err := os.Stat(server.journal); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("recover left a journal behind: %v", err)
	}
	server.requireState(t)
}

// TestRedirectedDeleteIsNotADeletion answers DELETE with a redirect to a page
// that works. Following it would turn the DELETE into a GET and report a pod as
// deleted that is still running.
func TestRedirectedDeleteIsNotADeletion(t *testing.T) {
	for _, status := range []int{
		http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther,
		http.StatusTemporaryRedirect, http.StatusPermanentRedirect,
	} {
		var requests []string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests = append(requests, r.Method+" "+r.URL.Path)
			if r.URL.Path == "/pods/own-1" {
				http.Redirect(w, r, "/elsewhere", status)
			}
		}))
		provider := gogpupodguard.NewRunPod(server.URL, processTestKey)
		for _, client := range []*http.Client{nil, server.Client()} {
			provider.HTTPClient = client
			if err := provider.Delete(context.Background(), "own-1"); err == nil {
				t.Errorf("status %d: Delete reported success", status)
			}
		}
		server.Close()
		if want := []string{"DELETE /pods/own-1", "DELETE /pods/own-1"}; !slices.Equal(requests, want) {
			t.Errorf("status %d: requests = %v, want %v", status, requests, want)
		}
	}
}

// TestProviderVersionsOverTheirBoundary runs one rental through the Provider
// interface with both versions: Simulated in memory and RunPod over HTTP.
func TestProviderVersionsOverTheirBoundary(t *testing.T) {
	server := newPodServer(t, filepath.Join(t.TempDir(), "journal.jsonl"))
	runPod := gogpupodguard.NewRunPod(server.URL, processTestKey)
	runPod.Template = gogpupodguard.RunPodPodTemplate{GPUTypeID: "gpu-type-1", ImageName: "image:latest"}
	for name, provider := range map[string]gogpupodguard.Provider{
		"Simulated": gogpupodguard.NewSimulated(),
		"RunPod":    runPod,
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			pod, err := provider.Create(ctx, "podguard-contract")
			if err != nil {
				t.Fatal(err)
			}
			if pod.ID == "" || pod.Name != "podguard-contract" {
				t.Fatalf("created pod = %+v", pod)
			}
			if got, err := provider.Get(ctx, pod.ID); err != nil || got.ID != pod.ID {
				t.Fatalf("Get = %+v, %v", got, err)
			}
			listed := func() bool {
				pods, err := provider.List(ctx)
				if err != nil {
					t.Fatal(err)
				}
				return slices.ContainsFunc(pods, func(p gogpupodguard.Pod) bool { return p.ID == pod.ID })
			}
			if !listed() {
				t.Fatal("the created pod is not listed")
			}
			if err := provider.Delete(ctx, pod.ID); err != nil {
				t.Fatal(err)
			}
			if listed() {
				t.Fatal("the deleted pod is still listed")
			}
			if _, err := provider.Get(ctx, pod.ID); !errors.Is(err, gogpupodguard.ErrNotFound) {
				t.Fatalf("Get after Delete = %v, want ErrNotFound", err)
			}
		})
	}
}

// TestKeyNeverAppearsInOutput gives podguard its key through RUNPOD_API_KEY and
// looks for it in everything the program leaves behind: its output and the
// journal, in a rental that works and in one where the server refuses every
// request and repeats the key in its answer.
func TestKeyNeverAppearsInOutput(t *testing.T) {
	bin := buildCLI(t)
	requireNoKey := func(t *testing.T, output, journal string) {
		t.Helper()
		data, err := os.ReadFile(journal)
		if err != nil {
			t.Fatal(err)
		}
		if len(data) == 0 {
			t.Fatal("the journal is empty")
		}
		if strings.Contains(string(data), processTestKey) {
			t.Fatalf("the journal contains the key:\n%s", data)
		}
		if strings.Contains(output, processTestKey) {
			t.Fatalf("the output contains the key:\n%s", output)
		}
	}
	t.Run("rental that works", func(t *testing.T) {
		dir := t.TempDir()
		server := newPodServer(t, filepath.Join(dir, "journal.jsonl"))
		var output bytes.Buffer
		cmd := podguardCommand(bin, &output, runArgs(server)...)
		cmd.Env = append(cmd.Env, rentedStartedEnv+"="+filepath.Join(dir, "started"))
		if code := exitCode(t, cmd.Run()); code != 7 {
			t.Fatalf("exit code = %d, want 7; output: %s", code, output.String())
		}
		server.requireState(t, "own-1")
		requireNoKey(t, output.String(), server.journal)
	})
	t.Run("server that repeats the key", func(t *testing.T) {
		refusing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, r.Header.Get("Authorization"), http.StatusInternalServerError)
		}))
		defer refusing.Close()
		server := &podServer{Server: refusing, journal: filepath.Join(t.TempDir(), "journal.jsonl")}
		var output bytes.Buffer
		if code := exitCode(t, podguardCommand(bin, &output, runArgs(server)...).Run()); code == 0 {
			t.Fatal("podguard returned 0 although nothing could be rented")
		}
		if !strings.Contains(output.String(), "500") {
			t.Fatalf("the error does not name the refusal: %s", output.String())
		}
		requireNoKey(t, output.String(), server.journal)
	})
}
