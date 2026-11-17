package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"
)

// withSignalContext gives a one-shot command the signal handling start has: SIGINT or
// SIGTERM cancels the command's context, so whatever it is waiting on (a proof, a
// receipt) ends with an error and the command exits through its deferred releases
// (prover connection, Cosmos client, signer lock). Every cmd.Context() after this call
// is the signal-aware one.
//
// After the first signal the default behaviour comes back (context.AfterFunc runs stop
// once the context ends), so a second Ctrl-C still kills a step that does not watch the
// context. The caller defers the returned stop.
func withSignalContext(cmd *cobra.Command) (stop func()) {
	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	context.AfterFunc(ctx, stop)
	cmd.SetContext(ctx)
	return stop
}
