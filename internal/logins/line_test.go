package logins

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoginPaceBySlots(t *testing.T) {
	for _, tt := range []struct {
		slots, burst int
		spacing      time.Duration
	}{
		{0, 20, 3 * time.Second},
		{1, 20, 3 * time.Second},
		{3, 60, time.Second},
		{5, 100, 600 * time.Millisecond},
		{10, 100, 600 * time.Millisecond},
	} {
		t.Run(fmt.Sprintf("slots %d", tt.slots), func(t *testing.T) {
			l := loginHome(t)
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				for n := 1; n <= tt.burst+3; n++ {
					connectShared(t, l, tt.slots)
					require.Equal(t, time.Duration(max(0, n-tt.burst))*tt.spacing, time.Since(start), "login %d", n)
				}
			})
		})
	}
}

func connectShared(t *testing.T, l *Limiter, slots int) {
	t.Helper()
	turn, err := l.Before(t.Context(), "x", true, WithSlots(slots))
	require.NoError(t, err)
	turn.Finish(true)
}

// Two rr processes can have different slots for an entry, or one is too old to
// know slots. Every login counts for both.
func TestLoginDifferentSlotsShareTheRecords(t *testing.T) {
	l := loginHome(t)
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		for range 30 {
			connectShared(t, l, 2)
		}
		require.Zero(t, time.Since(start))
		connectShared(t, l, 1)
		require.Equal(t, 3*time.Second, time.Since(start))
		for range 9 {
			connectShared(t, l, 2)
		}
		require.Equal(t, 3*time.Second, time.Since(start))
		connectShared(t, l, 2)
		assert.Equal(t, 4500*time.Millisecond, time.Since(start), "the other's login used up one of the 40")
	})
}

func TestLoginOrder(t *testing.T) {
	l := loginHome(t)
	synctest.Test(t, func(t *testing.T) {
		for range 20 {
			connect(t, l, "x", true)
		}
		start := time.Now()
		var group sync.WaitGroup
		var mu sync.Mutex
		var order []int
		for n := range 8 {
			group.Go(func() {
				connect(t, l, "x", n%2 == 0).Answered()
				mu.Lock()
				defer mu.Unlock()
				order = append(order, n)
			})
			synctest.Wait() // all arrive at one moment of the bubble's clock, one after another
		}
		group.Wait()
		assert.Equal(t, []int{0, 1, 2, 3, 4, 5, 6, 7}, order)
		assert.InDelta(t, 24, time.Since(start).Seconds(), 2, "the line doesn't slow the pace down")
	})
}

var errPaced = errors.New("has to wait")

// lineClock returns a limiter whose clock only moves when the test moves it, for
// an entry that has just spent its burst. It fails with errPaced instead of
// waiting, and returns what it told the user.
func lineClock(t *testing.T) (l *Limiter, advance func(time.Duration), try func() string) {
	t.Helper()
	l = loginHome(t)
	now := time.Unix(1000, 0)
	l.Now = func() time.Time { return now }
	for range 20 {
		connect(t, l, "x", true)
	}
	try = func() string {
		t.Helper()
		var notice string
		caller := &Limiter{
			Now:    l.Now,
			Wait:   func(context.Context, time.Duration) error { return errPaced },
			Notice: func(_, message string) { notice = message },
		}
		turn, err := caller.Before(t.Context(), "x", true)
		if err != nil {
			require.ErrorIs(t, err, errPaced)
			return notice
		}
		turn.Finish(false) // gives the login back, so that a test can go on
		return "logged in"
	}
	return l, func(d time.Duration) { now = now.Add(d) }, try
}

// standInLine puts another rr in line, which doesn't look at the records again.
// stop makes it give up, as Ctrl+C does.
func standInLine(t *testing.T, l *Limiter) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	waits := make(chan struct{})
	done := make(chan error, 1)
	other := &Limiter{Now: l.Now, Wait: func(ctx context.Context, _ time.Duration) error {
		close(waits)
		<-ctx.Done()
		return ctx.Err()
	}}
	go func() {
		_, err := other.Before(ctx, "x", true)
		done <- err
	}()
	select {
	case <-waits:
	case err := <-done:
		cancel()
		t.Fatalf("didn't wait: %v", err)
	}
	stop = sync.OnceFunc(func() {
		cancel()
		assert.ErrorIs(t, <-done, context.Canceled)
	})
	t.Cleanup(stop)
	return stop
}

func TestLoginLine(t *testing.T) {
	const advice = " To run several commands on a host, join them in one 'rr run', which logs in once."
	l, advance, try := lineClock(t)
	assert.Equal(t, "Waiting 3s before logging in to x: rr has logged in 20 times in the last minute."+advice, try())
	first := standInLine(t, l)
	assert.Equal(t, "Waiting about 6s before logging in to x: 1 other rr command goes first, and rr has logged in 20 times in the last minute."+advice, try())
	second := standInLine(t, l)
	assert.Equal(t, "Waiting about 9s before logging in to x: 2 other rr commands go first, and rr has logged in 20 times in the last minute."+advice, try())

	advance(3 * time.Second)
	assert.Contains(t, try(), "2 other rr commands go first", "a login is due, and it isn't the newcomer's")
	first()
	assert.Contains(t, try(), "1 other rr command goes first")
	second()
	assert.Equal(t, "logged in", try(), "those who gave up don't hold up the line")
}

func TestLoginSuspendedWaiter(t *testing.T) {
	l, advance, try := lineClock(t)
	standInLine(t, l)
	advance(9 * time.Second)
	assert.Contains(t, try(), "1 other rr command goes first")
	advance(time.Second)
	assert.Equal(t, "logged in", try())
}

// An older rr doesn't look at the line. It takes a login when one is due, and
// the line goes on after it.
func TestLoginOlderVersionPassesTheLine(t *testing.T) {
	l, advance, _ := lineClock(t)
	start := l.Now()
	waited := 0
	l.Wait = func(_ context.Context, d time.Duration) error {
		advance(d)
		if waited++; waited == 1 {
			return l.update(t.Context(), func(s store, now time.Time) error {
				_, f, err := s.add("x", login, now)
				return errors.Join(err, f.Close())
			})
		}
		return nil
	}
	connect(t, l, "x", true)
	assert.Equal(t, 6*time.Second, l.Now().Sub(start))
}

// TestLineChild stands in line until the parent kills it.
func TestLineChild(t *testing.T) {
	stamp, err := strconv.ParseInt(os.Getenv("RR_CHILD_TEST_TIME"), 10, 64)
	if err != nil {
		return // not started by TestLoginKilledWaiter
	}
	l := &Limiter{
		Now: func() time.Time { return time.Unix(stamp, 0) },
		Wait: func(ctx context.Context, _ time.Duration) error {
			fmt.Println("in line")
			<-ctx.Done()
			return ctx.Err()
		},
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	_, err = l.Before(ctx, "x", true)
	require.NoError(t, err)
}

func TestLoginKilledWaiter(t *testing.T) {
	l, advance, try := lineClock(t)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestLineChild$")
	child.Env = append(os.Environ(), fmt.Sprintf("RR_CHILD_TEST_TIME=%d", l.Now().Unix()))
	out, err := child.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, child.Start())
	lines := bufio.NewScanner(out)
	require.True(t, lines.Scan())
	require.Equal(t, "in line", lines.Text())
	advance(3 * time.Second)
	assert.Contains(t, try(), "1 other rr command goes first")

	require.NoError(t, child.Process.Kill())
	require.Error(t, child.Wait())
	assert.Equal(t, "logged in", try())
}
