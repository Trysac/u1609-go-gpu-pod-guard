// Package gogpupodguard rents a GPU pod for exactly one command, enforces
// spending and time limits, and deletes it afterwards, with recovery after a crash.
//
// Use [Run] from a CLI or embed [Guard] in a program. Two providers are
// included: [Simulated], an in-memory provider for tests and local demos,
// and [RunPod], an HTTP adapter for the RunPod REST API. A [Journal] on disk
// records intent so [Recover] can clean up after a crash.
package gogpupodguard
