# Project record

- **Name**: go-gpu-pod-guard
- **Module**: `github.com/Trysac/u1609-go-gpu-pod-guard`
- **Package**: `gogpupodguard`
- **Language**: Go 1.24+; standard library only
- **Objective**: Rent a GPU pod for exactly one command under a spending and time limit, delete it afterwards (success, failure, signal, timeout and spending limit), and recover pods left alive after a crash from an on-disk journal.
- **Scope**: A single Go package at the repository root plus `cmd/podguard/main.go`; public API `Run`, `Guard`, `Provider`, `Simulated`, `RunPod`, `Journal`, `Recover`; provider interface `Create`, `List`, `Get`, `Delete`; `Simulated` in-memory provider with a `Fail` hook; `RunPod` REST adapter; JSON Lines journal with `Sync`; CLI subcommands `run`, `recover`, `list`, `cost` with `--json`; exit codes `3` and `4`; journal paths opened through `os.OpenRoot`; tests with no network beyond `127.0.0.1`.
- **Out of scope**: other providers, choosing the cheapest GPU, network volumes.
- **Status**: early development; the RunPod adapter has never been run against a real RunPod account.
