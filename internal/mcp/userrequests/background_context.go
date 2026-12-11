package userrequests

import (
	"context"
	"time"

	errors "github.com/Laisky/errors/v2"
)

// backgroundShutdownGrace is how long a started background pass may keep
// running after its worker is canceled. A short statement can still finish
// cleanly, while shutdown stays well inside b1's 30 s stop grace period
// (HTTP draining alone may take 10 s and runs at the same time).
const backgroundShutdownGrace = 5 * time.Second

// errBackgroundShutdown is the cause of a pass interrupted by shutdown.
var errBackgroundShutdown = errors.New("background pass interrupted: worker canceled and shutdown grace elapsed")

// detachedPassContext returns the context for one background pass. The pass
// outlives cancellation of parent by at most backgroundShutdownGrace and never
// runs longer than timeout, so a pass stalled on a lock cannot keep its
// connection, transaction or locks after shutdown. Every pass it bounds is
// safe to interrupt: a rolled-back transaction leaves its rows for the next
// pass. Callers must call the returned cancel function.
func detachedPassContext(parent context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancelCause := context.WithCancelCause(context.WithoutCancel(parent)) //nolint:contextcheck // bounded below by timeout and the shutdown grace
	ctx, cancelTimeout := context.WithTimeout(ctx, timeout)
	stop := context.AfterFunc(parent, func() {
		timer := time.NewTimer(backgroundShutdownGrace)
		defer timer.Stop()
		select {
		case <-ctx.Done():
		case <-timer.C:
			cancelCause(errBackgroundShutdown)
		}
	})
	return ctx, func() {
		stop()
		cancelTimeout()
		cancelCause(context.Canceled)
	}
}
