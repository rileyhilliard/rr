package lock

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/host"
)

// waitingFor returns the runs in line for conn's host.
func waitingFor(t *testing.T, conn *host.Connection, cfg config.LockConfig) []QueuedRun {
	t.Helper()
	usage, err := ReadUsage(conn, cfg)
	require.NoError(t, err)
	return usage.Waiting
}

// Everyone waiting is listed in line order, whichever rr wrote the ticket.
// A ticket whose content says nothing useful still gives its pid and time.
func TestReadUsage_WaitingInOrder(t *testing.T) {
	cfg, conn := freeLocalLock(t, time.Second)
	writeTicket(t, cfg, "1000000003-33-cccccccc-r644870f4",
		`{"user":"sam","hostname":"laptop","command":"rr verify","dir":"/srv/rr/repo","pid":33,"since":"2026-01-02T03:04:05Z","resuming":true}`+"\n")
	writeTicket(t, cfg, "1000000001-11-aaaaaaaa", "")
	writeTicket(t, cfg, "1000000002-22-bbbbbbbb-w045ad805", "{\"user\":\"half a\nticket")
	writeTicket(t, cfg, "1000000004-44-dddddddd-w045ad805", `{"user":"kim","pid":"not a number"}`)
	writeTicket(t, cfg, "notes.txt", `{"user":"nobody","pid":1}`)
	writeTicket(t, cfg, "1000000000-10-eeeeeeee-w045ad805", `{"user":"gone","pid":10}`)
	expired := time.Now().Add(-ticketTTL - 10*time.Second)
	require.NoError(t, os.Chtimes(filepath.Join(on(cfg).QueueDir(), "1000000000-10-eeeeeeee-w045ad805"), expired, expired))
	before := queued(t, cfg)

	assert.Equal(t, []QueuedRun{
		{PID: 11, Since: time.Unix(1000000001, 0)},
		{PID: 22, Since: time.Unix(1000000002, 0)},
		{User: "sam", Hostname: "laptop", Command: "rr verify", Dir: "/srv/rr/repo", PID: 33,
			Since: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), Resuming: true},
		{PID: 44, Since: time.Unix(1000000004, 0)},
	}, waitingFor(t, conn, cfg))
	assert.Equal(t, before, queued(t, cfg), "listing removes nothing")
}
