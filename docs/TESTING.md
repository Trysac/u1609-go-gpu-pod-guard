# Testing

## Strategy

The tests are Go tests in the root package; the CLI exit-code test builds and runs the `cmd/podguard` executable as a subprocess. The named tests that exist are:

- `TestForeignPodsAreNeverTouched` — creates own and foreign pods, runs `Recover`, and asserts that only own pods are deleted and foreign pods are untouched.
- `TestCrashAtEveryStepIsRecovered` — uses `Simulated.Fail` to inject a crash at every provider step, then asserts that `Recover` leaves zero own pods and every foreign pod untouched.
- `TestLostCreateAnswerIsRecovered` — simulates a lost answer to `Create`, then `Recover` finds the pod by its `intent` tag name and deletes it.
- `TestRunPodRecordedAnswers` — exercises the `RunPod` adapter against hand-written recorded HTTP answers on `127.0.0.1`; no account data and no real rental.
- `TestExitCodes` — builds and runs the CLI binary and asserts the command's own exit code, `3` for a limit, and `4` for a delete failure with the pod id on standard error.
- `TestProcessRunRentsWaitsAndDeletes` — runs the built program against an HTTP server on `127.0.0.1` that keeps a list of pods, and checks that every entry is in the journal on disk before the request it announces arrives.
- `TestProcessRecoverAfterKill` — kills the program while its command runs, then `podguard recover` deletes the pod it left and no other.
- `TestProcessRecoverNeedsItsJournal` — `podguard recover` with a journal that does not exist fails and creates nothing.
- `TestRedirectedDeleteIsNotADeletion` — a `DELETE` answered with a redirect is an error and the redirect is not followed.
- `TestCLIProcessSignalDeletesPod` — `SIGINT`, `SIGTERM` and `SIGHUP` each end with the pod deleted (skipped on Windows, which cannot send them to a child process).
- `TestProviderVersionsOverTheirBoundary` — one rental through the `Provider` interface with `Simulated` and with `RunPod` over HTTP.
- `TestKeyNeverAppearsInOutput` — runs the program with `RUNPOD_API_KEY` set and asserts that the key never appears in the journal or in its output, also when the server repeats it in an error.

The tests also cover a delete error with retry and stop by spending. No test rents anything, contacts a remote service, uses a GPU or uses a real model.

## Running

```sh
go test -cover .
go run ./scripts/check
```

The gate enforces at least 80% statement coverage, `gofmt`, `go vet`, and secret scanning.
