package parallel

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stoppedAfter starts a command per entry of cleanups, which ends that long
// after it's told to stop, and stops them all. It returns how long each had to
// wait for that.
func stoppedAfter(t *testing.T, cleanups ...time.Duration) []time.Duration {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	var turns stopTurns
	told := make(chan time.Duration, len(cleanups))
	var start time.Time
	var commands sync.WaitGroup
	defer commands.Wait()
	for _, cleanup := range cleanups {
		turn, over := turns.inTurn(ctx)
		commands.Go(func() {
			defer over()
			<-turn.Done()
			assert.ErrorIs(t, turn.Err(), context.Canceled)
			told <- time.Since(start)
			time.Sleep(cleanup)
		})
	}
	synctest.Wait()
	assert.Empty(t, told, "none stops before the run does")
	start = time.Now()
	cancel()
	waited := make([]time.Duration, len(cleanups))
	for i := range waited {
		waited[i] = <-told
	}
	return waited
}

func TestStopTurns(t *testing.T) {
	const quick, slow = 100 * time.Millisecond, time.Minute
	tests := []struct {
		name     string
		cleanups []time.Duration
		want     []time.Duration
	}{
		{"the next one's turn comes once a command is over", []time.Duration{quick, quick, quick}, []time.Duration{0, quick, 2 * quick}},
		{"a command that cleans up for long doesn't keep the rest waiting", []time.Duration{slow, slow, slow}, []time.Duration{0, stopTurnLength, 2 * stopTurnLength}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { assert.Equal(t, tt.want, stoppedAfter(t, tt.cleanups...)) })
		})
	}
}

// A command that ended by itself takes no turn.
func TestStopTurns_EndedCommandKeepsNobodyWaiting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		var turns stopTurns
		_, over := turns.inTurn(ctx)
		over()
		turn, over := turns.inTurn(ctx)
		defer over()
		cancel()
		synctest.Wait()
		require.Error(t, turn.Err())
	})
}

// The SSH client kills a command whose time ran out, and only asks one that was
// canceled to stop.
func TestStopTurns_KeepsTheDeadlineAsTheReason(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		var turns stopTurns
		turn, over := turns.inTurn(ctx)
		defer over()
		<-turn.Done()
		assert.ErrorIs(t, turn.Err(), context.DeadlineExceeded)
	})
}
