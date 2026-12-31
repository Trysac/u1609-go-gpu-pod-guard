# Architecture

## Purpose

`go-gpu-pod-guard` rents a GPU pod for exactly one command, enforces limits, and deletes the pod when the command ends. A deletion that keeps failing is reported with exit code 4. The core design separates the provider interface, the journal, the guard orchestration, and the recovery path.

## Components

- **Provider** (`provider.go`): interface with `Create`, `List`, `Get`, and `Delete`. Two implementations: `Simulated` (in-memory) and `RunPod` (HTTP REST adapter).
- **Journal** (`journal.go`): append-only JSON Lines file. Entries `intent`, `created`, `deleting`, `deleted` are written and synced before each action. The intent tag is recorded before `Create`, so a lost create response can be recovered by name.
- **Guard** (`guard.go`): orchestrates `tag generation -> journal intent -> create -> check price -> wait until ready (Provider.Get polling) -> run command -> deferred delete`. The cleanup is registered as soon as the pod exists, so a failing journal write does not prevent the deletion. If the create answer is lost, the guard looks for the pod by its tag and deletes it. A failed delete is tried four times, with waits of 1, 2 and 4 seconds. A pod that is not ready within `MaxReadyWait` (15 minutes by default) is deleted. The delete uses a fresh context with a 2-minute timeout so a cancelled caller does not prevent cleanup. Limits cancel the command context via a `Clock` interface; a cancellation of the caller's own context is reported separately from a limit.
- **Recover** (`recover.go`): lists pods and deletes only those whose name matches a journal intent tag. Foreign pods are untouched.
- **CLI** (`cli.go`, `cmd/podguard/main.go`): thin wrapper around `Run`; provider selection via `--provider simulated|runpod`.

## Key design decisions

- **Journal before create**: ensures that even if the create response is lost, the pod's tag is known and can be recovered.
- **Crash simulation**: `Simulated.Fail` can return `CrashError`; the guard detects it and skips its deferred cleanup, leaving the pod for `Recover`.
- **Deferred cleanup with own context**: the `defer` in `Guard.Run` executes regardless of command exit, but uses `context.Background()` to avoid cancellation from the original context.
- **File safety**: user-supplied file paths (the journal) are opened through a directory root: `os.OpenRoot` on the directory that holds the file (in `journalroot.go`), which refuses a file that is a symbolic link leading out of that directory. The directory itself is the caller's choice.

## Threat model

See `docs/SECURITY.md`.
