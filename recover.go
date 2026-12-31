package gogpupodguard

import (
	"context"
	"errors"
)

// Recover lists pods from provider and deletes every pod whose name was
// written as an intent in journal. Foreign pods are left untouched.
//
// The error wraps ErrDeleteFailed when a pod could not be deleted.
//
// Deletion uses a fresh context so a cancelled caller does not stop cleanup.
func Recover(ctx context.Context, provider Provider, journal *Journal) error {
	pods, err := provider.List(ctx)
	if err != nil {
		return err
	}
	intents, err := journal.IntentTags(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, pod := range pods {
		if !intents[pod.Name] {
			continue
		}
		delCtx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
		errs = append(errs, deletePod(delCtx, defaultClock(), provider, journal, pod.Name, pod.ID))
		cancel()
	}
	return errors.Join(errs...)
}
