package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/Trysac/u1609-go-gpu-pod-guard"
)

func main() {
	// Cancelling the context on a signal is what makes the deferred deletion in
	// Guard.Run run: the process must not die before cleanup.
	signals := []os.Signal{os.Interrupt, syscall.SIGTERM}
	// SIGHUP arrives when the terminal closes. Under nohup it is ignored, and
	// it stays ignored so that the command goes on.
	if !signal.Ignored(syscall.SIGHUP) {
		signals = append(signals, syscall.SIGHUP)
	}
	ctx, stop := signal.NotifyContext(context.Background(), signals...)
	code := gogpupodguard.Run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}
