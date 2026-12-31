# go-gpu-pod-guard

A forgotten GPU quietly spends the balance, above all when the program that rented it crashes. `podguard` rents a GPU pod for exactly one command, under the spending and time limits you set, and deletes the pod again on success, on failure, on a signal (Ctrl+C, `SIGTERM`, or `SIGHUP` when the terminal closes), on a timeout and when the limit is reached. A deletion that fails is tried four times; if it still fails, the exit code is `4` and the pod id is printed, because that pod may still cost money. If the process dies, `podguard recover` deletes whatever stayed alive by matching pod names against `intent` tags in the journal. Every example below uses fictitious data.

## Install

The package is not published: install it from the repository.

```sh
git clone https://github.com/Trysac/u1609-go-gpu-pod-guard.git
cd u1609-go-gpu-pod-guard
go build -o podguard ./cmd/podguard
```

## Quick start

The default provider is `simulated`, an in-memory provider that rents nothing and costs nothing, so the examples run anywhere.

```sh
podguard run --max-usd 1 --max-minutes 10 -- sh -c 'echo hello'
```

The package can also be called directly. `Run` has the signature `Run(context.Context, []string, io.Writer, io.Writer) int`:

```go
package main

import (
    "context"
    "os"

    gogpupodguard "github.com/Trysac/u1609-go-gpu-pod-guard"
)

func main() { os.Exit(gogpupodguard.Run(context.Background(), os.Args[1:], os.Stdout, os.Stderr)) }
```

Inspect what exists and what it costs, as text or as JSON:

```sh
podguard list --provider simulated
podguard list --provider simulated --json
podguard cost --provider simulated
podguard cost --provider simulated --json
```

After a crash (a lost answer, a killed process), delete every pod this tool created and left behind; pods created by anything else are never touched:

```sh
podguard recover --provider simulated
```

## Commands and flags

- `podguard run [flags] -- <command>` rents a pod, waits until the provider reports it as ready, runs the command and deletes the pod.
- `podguard recover` lists the pods and deletes only those whose name is a tag written in the journal as `intent`.
- `podguard list` prints the pods; `--json` prints them as a JSON array.
- `podguard cost` prints the total hourly cost; `--json` prints an object with `total_hourly_usd` and `pod_count`.

Flags of `run`:

| Flag | Meaning |
| --- | --- |
| `--provider simulated|runpod` | provider to rent from (default `simulated`) |
| `--max-usd N` | maximum total spend in USD |
| `--max-minutes T` | maximum wall-clock minutes |
| `--max-hourly-usd N` | refuse a pod whose hourly price is higher |
| `--max-ready-minutes N` | give up and delete the pod if it is not ready after N minutes (default 15) |
| `--journal PATH` | journal file (default `podguard.journal`) |
| `--base-url URL` | RunPod API base URL (default `https://rest.runpod.io/v1`) |
| `--gpu-type-id ID` | RunPod GPU type ID (required for `runpod`) |
| `--image-name IMAGE` | RunPod container image name (required for `runpod`) |

Reaching a limit cancels the command context and the pod is deleted. A limit of `0` means no limit, and that is the default: without `--max-usd` or `--max-minutes` the pod runs until the command ends, and `run` prints a warning; a negative limit is an error. If `--max-usd` or `--max-hourly-usd` is set and the provider reports no hourly price, the pod is deleted and the run ends with exit code `3`, because the limit cannot be enforced.

`--max-usd` is enforced as time: the hourly price reported at creation gives the longest run that fits the limit. Storage, network and later price changes are not counted.

## Exit codes

- the command's own exit code when it ran;
- `3` when a limit was reached;
- `4` when `run` or `recover` could not delete a pod, with its id on standard error;
- `1` for usage errors and for a run that could not start or wait for the pod.

## Journal and recovery

The journal is a JSON Lines file written and synced before each action, with `intent`, `created`, `deleting` and `deleted` entries, each carrying the tag and the pod id when known. The tag is `podguard-` plus 16 hexadecimal characters from `crypto/rand`, and it is the name of the pod, so a pod whose create answer was lost is found again by name. `run` looks for it at once and deletes it; if the lookup finds nothing or fails, the message says to run `podguard recover` later. A last line cut short by a crash is skipped when the journal is read; any other invalid line is an error. `recover` needs the journal that `run` wrote: a missing file is an error and is not created. The journal file is opened through a root on its directory (`os.OpenRoot`), so a journal that is a symbolic link to a file outside that directory is refused; which directory to use is your choice. A delete that returns `ErrNotFound` counts as deleted. `Recover` lists pods and deletes only those whose name is a tag written as `intent`; foreign pods are never touched. Do not run `recover` while a `run` that uses the same journal is still working: its pod is in the journal too and would be deleted. Threat model: [docs/SECURITY.md](docs/SECURITY.md).

## RunPod

`RunPod` is an adapter over the RunPod REST API (`https://rest.runpod.io/v1`, `/pods` and `/pods/{id}`).

- The API key is read only from the environment variable `RUNPOD_API_KEY` and is never written to the journal, to logs or to error messages. The rented command does not receive it.
- Redirects are not followed: a redirected request counts as failed, so it can never pass for a deletion.
- `--gpu-type-id` and `--image-name` are required: the adapter creates a pod with `{"name", "imageName", "gpuTypeIds": [<gpu-type-id>], "gpuCount": 1}`.
- `--max-hourly-usd` refuses a pod whose hourly price returned by the provider is higher, and the pod is deleted at once.
- A pod counts as ready when its status is `RUNNING` and it has a public IP or port mappings. A pod that exposes neither is deleted after `--max-ready-minutes`.
- `podguard` runs the command on your computer, not inside the pod, and does not pass the pod id or address to it.
- `--base-url` points the adapter at another endpoint of the same API (a test server, for example).
- `--journal` chooses the journal file used by `run` and by `recover`.

```sh
export RUNPOD_API_KEY=<your-key>
podguard run --provider runpod --gpu-type-id <gpu-type-id> --image-name <image> \
  --max-hourly-usd 0.5 --max-usd 1 --max-minutes 10 --journal podguard.journal -- <command>
podguard list --provider runpod
podguard cost --provider runpod --json
podguard recover --provider runpod --journal podguard.journal
```

The adapter and its recorded answers were written by hand from the public RunPod API documentation, and the adapter has never been run against a real RunPod account. No test rents anything: tests use the simulated provider and local HTTP recordings on `127.0.0.1` only.

## How to verify

```sh
make ci
```

`make ci` runs the same checks as CI and finishes in under three minutes. To run the parts by hand:

```sh
gofmt -l .
go vet ./...
go test -race ./...
go test -cover .
```

The gate enforces at least 80% statement coverage.

## Public API

The module is `github.com/Trysac/u1609-go-gpu-pod-guard`, package `gogpupodguard`. Standard library only.

- `Run(ctx context.Context, args []string, stdout, stderr io.Writer) int` is the CLI entry point for `run`, `recover`, `list` and `cost`.
- `Provider` is an interface with `Create(ctx, name)`, `List(ctx)`, `Get(ctx, id)` and `Delete(ctx, id)`. `Pod` carries `ID`, `Name`, `HourlyUSD` and `Ready`; `ErrNotFound` reports a missing pod.
- `Simulated` keeps pods in a map behind a mutex; its public `Fail func(step string) error` hook is called before and after each operation.
- `RunPod` is an HTTP adapter with a configurable base URL and `*http.Client`; it reads the API key from `RUNPOD_API_KEY` and never puts the key in an error.
- `Journal` is an append-only JSON Lines file that calls `Sync` after each entry and records `intent`, `created`, `deleting` and `deleted`.
- `OpenJournal(path)` creates the file when it is missing; `OpenExistingJournal(path)` refuses a missing file and is the one to use before `Recover`.
- `Guard` holds a provider, journal, clock and limits. Its `Run` method rents a pod, waits via `Provider.Get`, runs the command and deletes the pod in a `defer` that uses its own context, so a cancelled caller does not stop the deletion.
- `Recover(ctx, provider, journal)` lists pods and deletes only those whose name is a tag written as `intent` in the journal.

Limits: `--max-usd`, `--max-minutes` and `--max-hourly-usd`. Reaching a limit cancels the command context; a price above `--max-hourly-usd` is refused and the pod is deleted. A `Delete` that returns `ErrNotFound` counts as deleted.

## Licence

MIT.
