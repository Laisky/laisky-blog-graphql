package userrequests

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestDetachedPassContextOutlivesCancellationOnlyForTheGrace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent, cancelParent := context.WithCancel(t.Context())
		ctx, cancel := detachedPassContext(parent, time.Minute)
		defer cancel()

		start := time.Now()
		cancelParent()
		synctest.Wait()
		require.NoError(t, ctx.Err(), "a started pass may finish a short statement after shutdown begins")

		<-ctx.Done()
		require.Equal(t, backgroundShutdownGrace, time.Since(start))
		require.ErrorIs(t, context.Cause(ctx), errBackgroundShutdown)
	})
}

func TestDetachedPassContextKeepsItsTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		ctx, cancel := detachedPassContext(t.Context(), time.Minute)
		defer cancel()
		<-ctx.Done()
		require.Equal(t, time.Minute, time.Since(start))
		require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
	})
}

func TestDetachedPassContextStartsTheGraceForAnAlreadyCanceledParent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent, cancelParent := context.WithCancel(t.Context())
		cancelParent()
		start := time.Now()
		ctx, cancel := detachedPassContext(parent, time.Minute)
		defer cancel()
		<-ctx.Done()
		require.Equal(t, backgroundShutdownGrace, time.Since(start))
	})
}

func TestDetachedPassContextReleasesEverythingWhenThePassEnds(t *testing.T) {
	// synctest fails the test if a timer goroutine is left blocked in the bubble.
	synctest.Test(t, func(t *testing.T) {
		parent, cancelParent := context.WithCancel(t.Context())
		ctx, cancel := detachedPassContext(parent, time.Minute)
		cancelParent()
		synctest.Wait()
		cancel()
		synctest.Wait()
		require.ErrorIs(t, ctx.Err(), context.Canceled)
	})
}
