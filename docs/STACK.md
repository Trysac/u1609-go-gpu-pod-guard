# Stack

- **Language**: Go 1.24+; the journal is opened through `os.OpenRoot`, which Go 1.24 added.
- **Standard library only**: `context`, `crypto/rand`, `encoding/json`, `flag`, `net/http`, `os`, `os/exec`, `os/signal`, `path/filepath`, `sync/atomic`, `time`.
- **Testing**: `go test` with `-race`; no external test dependencies.
- **CLI**: one binary at `cmd/podguard`.
