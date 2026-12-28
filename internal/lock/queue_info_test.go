package lock

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	rrerrors "github.com/rileyhilliard/rr/internal/errors"
)

// Everyone waiting is listed in line order, whichever rr wrote the ticket.
// A ticket whose content says nothing useful still gives its pid and time.
func TestListQueue_ReturnsLiveRunsInOrder(t *testing.T) {
	cfg, conn := freeLocalLock(t, time.Second)
	writeTicket(t, cfg, "1000000003-33-cccccccc-r644870f4",
		`{"user":"sam","hostname":"laptop","command":"rr verify","dir":"/srv/rr/repo","pid":33,"since":"2026-01-02T03:04:05Z","resuming":true}`+"\n")
	writeTicket(t, cfg, "1000000001-11-aaaaaaaa", "")
	writeTicket(t, cfg, "1000000002-22-bbbbbbbb-w045ad805", "{\"user\":\"half a\nticket")
	writeTicket(t, cfg, "1000000004-44-dddddddd-w045ad805", `{"user":"kim","pid":"not a number"}`)
	writeTicket(t, cfg, "notes.txt", `{"user":"nobody","pid":1}`)
	writeTicket(t, cfg, "1000000000-10-eeeeeeee-w045ad805", `{"user":"gone","pid":10}`)
	expired := time.Now().Add(-ticketTTL - 10*time.Second)
	require.NoError(t, os.Chtimes(filepath.Join(queueDir(cfg), "1000000000-10-eeeeeeee-w045ad805"), expired, expired))
	before := queued(t, cfg)

	runs, err := ListQueue(conn, cfg)
	require.NoError(t, err)
	assert.Equal(t, []QueuedRun{
		{PID: 11, Since: time.Unix(1000000001, 0)},
		{PID: 22, Since: time.Unix(1000000002, 0)},
		{User: "sam", Hostname: "laptop", Command: "rr verify", Dir: "/srv/rr/repo", PID: 33,
			Since: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), Resuming: true},
		{PID: 44, Since: time.Unix(1000000004, 0)},
	}, runs)
	assert.Equal(t, before, queued(t, cfg), "listing removes nothing")
}

func TestListQueue_NobodyEverWaited(t *testing.T) {
	cfg, conn := freeLocalLock(t, time.Second)
	runs, err := ListQueue(conn, cfg)
	require.NoError(t, err)
	assert.Empty(t, runs)
}

// A queue that can't be read is an error, not an empty queue.
func TestListQueue_Unreadable(t *testing.T) {
	t.Run("queue dir is a file", func(t *testing.T) {
		cfg, conn := freeLocalLock(t, time.Second)
		require.NoError(t, os.MkdirAll(cfg.Dir, 0o755))
		require.NoError(t, os.WriteFile(queueDir(cfg), nil, 0o644))

		_, err := ListQueue(conn, cfg)
		require.True(t, rrerrors.IsCode(err, rrerrors.ErrLockFailed), "got %v", err)
		assert.Contains(t, err.Error(), queueDir(cfg))
	})

	t.Run("connection lost", func(t *testing.T) {
		cfg, _ := freeLocalLock(t, time.Second)
		conn, mock := newMockConnection("testhost")
		require.NoError(t, mock.Close())

		_, err := ListQueue(conn, cfg)
		require.True(t, rrerrors.IsCode(err, rrerrors.ErrSSH), "got %v", err)
	})

	t.Run("no connection", func(t *testing.T) {
		cfg, _ := freeLocalLock(t, time.Second)
		_, err := ListQueue(nil, cfg)
		require.True(t, rrerrors.IsCode(err, rrerrors.ErrLockFailed), "got %v", err)
	})
}
