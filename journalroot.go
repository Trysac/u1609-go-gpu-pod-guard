package gogpupodguard

import "os"

// journalRoot confines journal file access to the directory that holds the
// journal. It is built on os.OpenRoot, which refuses any name that
// leaves the directory through ".." or a symbolic link.
type journalRoot struct {
	root *os.Root
}

func openJournalRoot(dir string) (*journalRoot, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	return &journalRoot{root: root}, nil
}

// OpenAppend opens name inside the root for appending. A missing file is
// created when create is set and is an error otherwise.
func (r *journalRoot) OpenAppend(name string, create bool) (*os.File, error) {
	flags := os.O_APPEND | os.O_WRONLY
	if create {
		flags |= os.O_CREATE
	}
	return r.root.OpenFile(name, flags, 0o644)
}

// Open opens name inside the root for reading.
func (r *journalRoot) Open(name string) (*os.File, error) {
	return r.root.Open(name)
}

// Close releases the directory root.
func (r *journalRoot) Close() error { return r.root.Close() }
