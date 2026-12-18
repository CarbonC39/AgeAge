//go:build !unix

package app

import (
	"context"
	"os"
	"os/signal"
)

func shutdownSignals(ctx context.Context) (context.Context, context.CancelFunc) {
	return signal.NotifyContext(ctx, os.Interrupt)
}

func reloadSignals() (<-chan os.Signal, func()) {
	return nil, func() {}
}
