// Command tokensight parses AI coding tool session logs into SQLite and
// exposes usage and cost metrics.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"
)

func main() {
	// SIGINT cancels the context rather than killing the process, so an
	// in-flight scan finishes its current file's transaction and leaves the
	// database consistent instead of half-committed.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := newRootCmd().ExecuteContext(ctx); err != nil {
		if errors.Is(err, context.Canceled) {
			fmt.Fprintln(os.Stderr, "interrupted; partial results were saved")
			os.Exit(130)
		}
		fmt.Fprintf(os.Stderr, "tokensight: %v\n", err)
		os.Exit(1)
	}
}
