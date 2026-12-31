# Journal-before-create and deferred deletion for crash safety

Status: accepted (generated, pending human review)

## Context

A forgotten GPU can silently spend money. The tool must survive process crashes, context cancellation, and lost HTTP responses.

## Decision

Write an `intent` entry to an append-only journal before calling `Provider.Create`, tag the pod with `podguard-` plus 16 hex characters, and perform deletion in a `defer` that uses its own context. If the provider signals a simulated crash (`CrashError`), the guard skips its cleanup so `Recover` can later delete the pod using the journal intents.

## Consequences

Recovery requires reading the journal; foreign pods are never touched because only intent tags are considered. The journal is synced after each entry, and user-provided paths are opened through `os.OpenRoot` on the directory that holds the journal.
