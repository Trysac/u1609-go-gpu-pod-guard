package gogpupodguard

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
)

// Journal is an append-only JSON Lines file recording the lifecycle of a
// rented pod. The caller must OpenJournal and later Close it.
type Journal struct {
	path string
	root *journalRoot
	file *os.File
	mu   sync.Mutex
}

type journalEntry struct {
	Op    string `json:"op"`
	Tag   string `json:"tag"`
	PodID string `json:"pod_id,omitempty"`
}

// OpenJournal opens (creating if needed) the journal at path in append mode.
//
// The file is reached through a root opened on the directory that holds it
// (os.OpenRoot), so a journal that is a symbolic link to a file outside its
// directory is refused. The directory itself is the caller's choice.
func OpenJournal(path string) (*Journal, error) {
	return openJournal(path, true)
}

// OpenExistingJournal opens the journal at path like OpenJournal, but a file
// that does not exist is an error. Recovery uses it: an empty journal created
// from a mistyped path would report that there is nothing to delete while a pod
// is still charging.
func OpenExistingJournal(path string) (*Journal, error) {
	return openJournal(path, false)
}

func openJournal(path string, create bool) (*Journal, error) {
	root, err := openJournalRoot(filepath.Dir(path))
	if err != nil {
		return nil, fmt.Errorf("gogpupodguard: open journal directory: %w", err)
	}
	file, err := root.OpenAppend(filepath.Base(path), create)
	if err != nil {
		_ = root.Close()
		return nil, fmt.Errorf("gogpupodguard: open journal: %w", err)
	}
	j := &Journal{path: path, root: root, file: file}
	if err := j.endPartialLine(); err != nil {
		return nil, errors.Join(err, j.Close())
	}
	return j, nil
}

// endPartialLine ends a line that a crash cut short, so that the next entry
// starts on a line of its own.
func (j *Journal) endPartialLine() error {
	file, err := j.root.Open(filepath.Base(j.path))
	if err != nil {
		return fmt.Errorf("gogpupodguard: open journal file: %w", err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return fmt.Errorf("gogpupodguard: read journal: %w", err)
	}
	if info.Size() == 0 {
		return nil
	}
	var last [1]byte
	if _, err := file.ReadAt(last[:], info.Size()-1); err != nil {
		return fmt.Errorf("gogpupodguard: read journal: %w", err)
	}
	if last[0] == '\n' {
		return nil
	}
	if _, err := j.file.WriteString("\n"); err != nil {
		return fmt.Errorf("gogpupodguard: write journal: %w", err)
	}
	return nil
}

// Close flushes and closes the journal.
func (j *Journal) Close() error {
	if j == nil {
		return nil
	}
	var errs []error
	if j.file != nil {
		if err := j.file.Close(); err != nil {
			errs = append(errs, err)
		}
		j.file = nil
	}
	if j.root != nil {
		if err := j.root.Close(); err != nil {
			errs = append(errs, err)
		}
		j.root = nil
	}
	return errors.Join(errs...)
}

func (j *Journal) write(entry journalEntry) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.file == nil {
		return errors.New("gogpupodguard: journal is closed")
	}
	enc := json.NewEncoder(j.file)
	if err := enc.Encode(entry); err != nil {
		return fmt.Errorf("gogpupodguard: write journal: %w", err)
	}
	return j.file.Sync()
}

// Intent records the tag that will be used to create the pod.
func (j *Journal) Intent(tag string) error {
	return j.write(journalEntry{Op: "intent", Tag: tag})
}

// Created records a successfully created pod.
func (j *Journal) Created(tag, podID string) error {
	return j.write(journalEntry{Op: "created", Tag: tag, PodID: podID})
}

// Deleting records the start of deletion.
func (j *Journal) Deleting(tag, podID string) error {
	return j.write(journalEntry{Op: "deleting", Tag: tag, PodID: podID})
}

// Deleted records a completed deletion.
func (j *Journal) Deleted(tag, podID string) error {
	return j.write(journalEntry{Op: "deleted", Tag: tag, PodID: podID})
}

// IntentTags returns the set of tags that have an "intent" entry in the journal.
//
// A line that a crash cut short is skipped: Create is called only after its
// intent was written and synced, so no pod can depend on such a line. Any other
// invalid line is an error.
func (j *Journal) IntentTags(ctx context.Context) (map[string]bool, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if j == nil || j.root == nil {
		return nil, errors.New("gogpupodguard: journal is closed")
	}
	file, err := j.root.Open(filepath.Base(j.path))
	if err != nil {
		return nil, fmt.Errorf("gogpupodguard: open journal file: %w", err)
	}
	defer file.Close()
	intents := make(map[string]bool)
	lines := bufio.NewScanner(file)
	for lines.Scan() {
		var entry journalEntry
		err := json.NewDecoder(bytes.NewReader(lines.Bytes())).Decode(&entry)
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("gogpupodguard: decode journal: %w", err)
		}
		if entry.Op == "intent" {
			intents[entry.Tag] = true
		}
	}
	if err := lines.Err(); err != nil {
		return nil, fmt.Errorf("gogpupodguard: read journal: %w", err)
	}
	return intents, nil
}
