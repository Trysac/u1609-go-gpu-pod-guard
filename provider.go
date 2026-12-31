package gogpupodguard

import (
	"context"
	"errors"
)

// ErrNotFound is returned when a provider cannot find a pod by ID.
var ErrNotFound = errors.New("gogpupodguard: pod not found")

// Pod describes a rented GPU pod.
type Pod struct {
	ID        string
	Name      string
	HourlyUSD float64
	Ready     bool
}

// Provider rents and releases GPU pods.
//
// Implementations must be safe for concurrent use and must return
// ErrNotFound from Delete when the pod is already gone.
type Provider interface {
	Create(ctx context.Context, name string) (Pod, error)
	List(ctx context.Context) ([]Pod, error)
	Get(ctx context.Context, id string) (Pod, error)
	Delete(ctx context.Context, id string) error
}
