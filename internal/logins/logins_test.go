package logins

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/pkg/sshutil"
)

func loginHome(t *testing.T) *Limiter {
	t.Helper()
	home := t.TempDir()
	for _, env := range []string{"HOME", "USERPROFILE", "TMPDIR", "TEMP", "TMP"} {
		t.Setenv(env, home)
	}
	return &Limiter{}
}

func connect(t *testing.T, l *Limiter, alias string, probe bool) *Turn {
	t.Helper()
	turn, err := l.Before(t.Context(), alias, probe)
	require.NoError(t, err)
	require.NotNil(t, turn)
	turn.Finish(true)
	return turn
}

func TestLoginPace(t *testing.T) {
	l := loginHome(t)
	var notices []string
	l.Notice = func(alias, message string) { notices = append(notices, alias+" "+message) }
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		for n := 1; n <= 30; n++ {
			connect(t, l, "x", true)
			require.Equal(t, time.Duration(max(0, n-20))*3*time.Second, time.Since(start), "login %d", n)
		}
		connect(t, l, "y", true)
		assert.Equal(t, 30*time.Second, time.Since(start))
		assert.Equal(t, []string{"x Waiting 3s before logging in to x: rr has logged in 20 times in the last minute. To run several commands on a host, join them in one 'rr run', which logs in once."}, notices)
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		_, err := l.Before(ctx, "x", false)
		require.ErrorIs(t, err, context.DeadlineExceeded)
	})
}

func TestLoginLookWindow(t *testing.T) {
	l := loginHome(t)
	now := time.Now()
	l.Now = func() time.Time { return now }
	for range 20 {
		connect(t, l, "x", false).Answered()
	}
	for range 20 {
		require.Empty(t, l.Look("rr ps", []string{"x"}), "runs don't count as looks")
	}
	now = now.Add(59 * time.Second)
	for range 20 {
		hit := l.Look("rr status", []string{"y", "x"})
		require.Equal(t, LookLimit{"x", "rr ps", 20, 20, time.Second}, hit)
	}
	assert.Empty(t, l.Look("rr ps", []string{"y"}), "a refusal doesn't charge the other hosts")
	now = now.Add(time.Second)
	assert.Empty(t, l.Look("rr status", []string{"x"}), "a loop must get back in after a minute")
}

func TestLoginConcurrentLooks(t *testing.T) {
	l := loginHome(t)
	var group sync.WaitGroup
	var admitted, refused int
	var mu sync.Mutex
	for range 30 {
		group.Go(func() {
			hit := l.Look("rr status", []string{"x"})
			mu.Lock()
			defer mu.Unlock()
			if hit.Total == 0 {
				admitted++
			} else {
				refused++
			}
		})
	}
	group.Wait()
	assert.Equal(t, 20, admitted)
	assert.Equal(t, 10, refused)
}

func TestLoginClockSetBack(t *testing.T) {
	l := loginHome(t)
	now := time.Now()
	l.Now = func() time.Time { return now }
	l.Wait = func(_ context.Context, d time.Duration) error {
		require.Equal(t, 3*time.Second, d)
		now = now.Add(d)
		return nil
	}
	for range 20 {
		connect(t, l, "x", true)
		require.Empty(t, l.Look("rr ps", []string{"x"}))
	}
	dir := filepath.Join(os.Getenv("HOME"), ".rr", "logins")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "garbage..."), nil, 0o600))
	now = now.Add(-24 * time.Hour)
	assert.Equal(t, time.Minute, l.Look("rr ps", []string{"x"}).RetryAfter)
	start := now
	connect(t, l, "x", true)
	assert.Equal(t, 3*time.Second, now.Sub(start))
	now = start.Add(time.Minute)
	assert.Empty(t, l.Look("rr ps", []string{"x"}))
	files, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.LessOrEqual(t, len(files), 4, "only garbage, the lock, one look and one login remain")
}

func TestLoginFallback(t *testing.T) {
	l := loginHome(t)
	home := os.Getenv("HOME")
	blocked := filepath.Join(home, ".rr")
	require.NoError(t, os.WriteFile(blocked, nil, 0o600))
	var warnings []string
	l.Notice = func(_, message string) { warnings = append(warnings, message) }
	for range 20 {
		require.Empty(t, l.Look("rr ps", []string{"x"}))
	}
	assert.Equal(t, 20, l.Look("rr ps", []string{"x"}).Total, "the temporary directory works")
	require.Empty(t, warnings)
	for _, name := range []string{"TMPDIR", "TEMP", "TMP"} {
		t.Setenv(name, blocked)
	}
	for range 2 {
		turn, err := l.Before(t.Context(), "x", false)
		require.NoError(t, err, "an unusable store must allow the login")
		turn.Finish(true)
		assert.Empty(t, l.Look("rr ps", []string{"x"}))
	}
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0], "Continuing without limits")
}

func TestLoginAnswerGrace(t *testing.T) {
	l := loginHome(t)
	now := time.Now()
	l.Now = func() time.Time { return now }
	for range 2 {
		turn := connect(t, l, "x", false)
		now = now.Add(time.Second)
		turn.Closed()
	}
	now = now.Add(10 * time.Second)
	for range 2 {
		turn := connect(t, l, "x", false)
		now = now.Add(5 * time.Second)
		turn.Closed()
	}
	_, err := l.Before(t.Context(), "x", false)
	require.ErrorIs(t, err, sshutil.ErrNoAnswer)
	assert.Contains(t, err.Error(), "last 2 times")
	now = now.Add(25 * time.Second)
	connect(t, l, "x", false)
	now = now.Add(12 * time.Second)
	_, err = l.Before(t.Context(), "x", false)
	require.ErrorIs(t, err, sshutil.ErrNoAnswer)
	assert.Contains(t, err.Error(), "'x' didn't answer the last 3 times rr logged in, most recently 12s ago. rr tries it again in 18s.")
	assert.Contains(t, err.Error(), "Use another host until then.")
}

func TestLoginLongPause(t *testing.T) {
	l := loginHome(t)
	now := time.Unix(100, 0)
	l.Now = func() time.Time { return now }
	connect(t, l, "x", false)
	for range 10 {
		connect(t, l, "x", false)
		now = now.Add(30 * time.Second)
	}
	connect(t, l, "x", false)
	now = now.Add(5 * time.Second)
	_, err := l.Before(t.Context(), "x", false)
	require.ErrorIs(t, err, sshutil.ErrNoAnswer)
	assert.Contains(t, err.Error(), "last 12 times")
	files, err := os.ReadDir(filepath.Join(os.Getenv("HOME"), ".rr", "logins"))
	require.NoError(t, err)
	assert.LessOrEqual(t, len(files), 3, "the lock and the two logins in the last minute")
}
