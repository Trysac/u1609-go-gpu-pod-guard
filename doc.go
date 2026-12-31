// Package gogpupodguard is a small, dependency-free Go library: Rents a GPU for one command under a spending limit and always deletes it, even after a crash
//
// The public API is every exported identifier of this root package. Functions are pure: they do
// no I/O, keep no global mutable state and report invalid input through returned errors.
package gogpupodguard
