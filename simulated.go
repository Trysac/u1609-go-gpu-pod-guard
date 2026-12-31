package gogpupodguard

import (
	"context"
	"fmt"
	"sort"
	"sync"
)

// CrashError is returned by a Simulated provider's Fail hook to simulate a
// process crash. The guard aborts without running its cleanup, leaving the
// pod behind for Recover.
type CrashError struct{}

func (CrashError) Error() string { return "simulated crash" }

// Simulated is an in-memory Provider for tests and local demos.
//
// The zero value is usable, but NewSimulated is clearer. A Fail hook, when
// non-nil, is called before and after every operation; returning an error
// makes the operation fail. Returning CrashError simulates a crash.
type Simulated struct {
	mu     sync.Mutex
	pods   map[string]Pod
	nextID int
	Fail   func(step string) error
}

// NewSimulated returns an empty Simulated provider.
func NewSimulated() *Simulated {
	return &Simulated{pods: make(map[string]Pod), nextID: 1}
}

func (s *Simulated) Create(ctx context.Context, name string) (Pod, error) {
	if err := ctx.Err(); err != nil {
		return Pod{}, err
	}
	if err := s.callFail("before Create"); err != nil {
		return Pod{}, err
	}
	s.mu.Lock()
	if s.pods == nil {
		s.pods = make(map[string]Pod)
	}
	id := fmt.Sprintf("pod-%d", s.nextID)
	s.nextID++
	pod := Pod{ID: id, Name: name, HourlyUSD: 1.0, Ready: true}
	s.pods[id] = pod
	s.mu.Unlock()
	if err := s.callFail("after Create"); err != nil {
		return Pod{}, err
	}
	return pod, nil
}

func (s *Simulated) List(ctx context.Context) ([]Pod, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := s.callFail("before List"); err != nil {
		return nil, err
	}
	s.mu.Lock()
	if s.pods == nil {
		s.pods = make(map[string]Pod)
	}
	pods := make([]Pod, 0, len(s.pods))
	for _, p := range s.pods {
		pods = append(pods, p)
	}
	s.mu.Unlock()
	sort.Slice(pods, func(i, j int) bool { return pods[i].ID < pods[j].ID })
	if err := s.callFail("after List"); err != nil {
		return nil, err
	}
	return pods, nil
}

func (s *Simulated) Get(ctx context.Context, id string) (Pod, error) {
	if err := ctx.Err(); err != nil {
		return Pod{}, err
	}
	if err := s.callFail("before Get"); err != nil {
		return Pod{}, err
	}
	s.mu.Lock()
	pod, ok := s.pods[id]
	s.mu.Unlock()
	if !ok {
		return Pod{}, ErrNotFound
	}
	if err := s.callFail("after Get"); err != nil {
		return Pod{}, err
	}
	return pod, nil
}

func (s *Simulated) Delete(ctx context.Context, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.callFail("before Delete"); err != nil {
		return err
	}
	s.mu.Lock()
	if s.pods == nil {
		s.pods = make(map[string]Pod)
	}
	_, ok := s.pods[id]
	if ok {
		delete(s.pods, id)
	}
	s.mu.Unlock()
	if !ok {
		return ErrNotFound
	}
	if err := s.callFail("after Delete"); err != nil {
		return err
	}
	return nil
}

func (s *Simulated) callFail(step string) error {
	if s.Fail != nil {
		return s.Fail(step)
	}
	return nil
}
