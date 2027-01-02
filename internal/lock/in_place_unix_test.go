//go:build !windows

package lock

// Runs on a host where nothing is synced: each works in its checkout, and one
// checkout can be inside another, as a worktree in .claude/worktrees is.

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/host"
)

const nestedDir = repoDir + "/.claude/worktrees/fix"

// inPlace is a connection for a run that works in checkout dir on a local host
// with this many slots.
func inPlace(dir string, slots int) *host.Connection {
	return host.NewLocalHostConnection("dev", config.Host{Local: true, Dir: dir, Slots: &slots})
}

func freeSlotsFor(t *testing.T, cfg config.LockConfig, conn *host.Connection) int {
	t.Helper()
	usage, err := ReadUsage(conn, cfg)
	require.NoError(t, err)
	return usage.FreeSlots(conn)
}

func TestInPlace_NestedCheckoutsShareAHost(t *testing.T) {
	for name, dirs := range map[string][2]string{"the outer one first": {repoDir, nestedDir}, "the inner one first": {nestedDir, repoDir}} {
		t.Run(name, func(t *testing.T) {
			cfg, _ := freeLocalLock(t, time.Second)
			first := hold(t, cfg, inPlace(dirs[0], 3))
			assert.Equal(t, 2, freeSlotsFor(t, cfg, inPlace(dirs[1], 3)))
			second := hold(t, cfg, inPlace(dirs[1], 3))
			for want, l := range []*Lock{first, second} {
				slot, _ := l.Slot()
				assert.Equal(t, want, slot)
				assert.False(t, l.Lost())
			}

			// Another run of either checkout still has to wait for it.
			for _, dir := range dirs {
				assert.Zero(t, freeSlotsFor(t, cfg, inPlace(dir, 3)))
				wait := refused(t, cfg, inPlace(dir+"/", 3))
				assert.Equal(t, WaitSameDir, wait.Reason)
				require.NotNil(t, wait.Conflict)
				assert.Equal(t, dir, wait.Conflict.Dir)
				assert.Contains(t, wait.Describe("dev"), "another run is using "+dir+": 'run in "+dir+"'")
			}
		})
	}
}

// Other machines can sync to the same host. rsync deletes what it doesn't know,
// so a run that syncs around a checkout can't be there together with its run.
func TestInPlace_BesideRunsThatSync(t *testing.T) {
	cfg, _ := freeLocalLock(t, time.Second)
	l := hold(t, cfg, inPlace(repoDir, 4))
	for _, dir := range []string{repoDir, "/srv/rr", "/"} {
		assert.Equal(t, WaitSameDir, refused(t, cfg, slotsIn(dir, 4)).Reason, dir)
	}
	hold(t, cfg, slotsIn(otherDir, 4))
	require.NoError(t, l.Release())
	hold(t, cfg, slotsIn(repoDir, 4))
	assert.Equal(t, WaitSameDir, refused(t, cfg, inPlace(repoDir, 4)).Reason)
	assert.Equal(t, WaitSameDir, refused(t, cfg, inPlace(nestedDir, 4)).Reason)
}

// A run lets one of a nested checkout have the host, and that one gets in while
// the first is coming back. Where runs sync, both directories are one.
func TestInPlace_YieldsToANestedCheckout(t *testing.T) {
	defer SetRetryIntervalForTesting(20 * time.Millisecond)()
	tests := []struct {
		name    string
		conn    func(dir string, slots int) *host.Connection
		slots   int
		held    string // the directory of the run that yields
		waits   string // and of the one in line
		demand  Demand
		yielded bool
	}{
		{"one slot, a nested checkout", inPlace, 1, repoDir, nestedDir, DemandHost, true},
		{"one slot, the checkout around it", inPlace, 1, nestedDir, repoDir, DemandHost, true},
		{"one slot, the same checkout", inPlace, 1, repoDir, repoDir, DemandNone, false},
		{"two slots, a nested checkout", inPlace, 2, repoDir, nestedDir, DemandSlot, true},
		{"two slots, the same checkout", inPlace, 2, repoDir, repoDir, DemandNone, false},
		{"two slots, a nested directory that's synced", slotsIn, 2, repoDir, nestedDir, DemandNone, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, _ := freeLocalLock(t, time.Second)
			l := hold(t, cfg, tt.conn(tt.held, tt.slots))
			if tt.slots > 1 {
				hold(t, cfg, tt.conn(otherDir, tt.slots))
			}
			waiter := lineUp(t, cfg, nil, tt.conn(tt.waits, tt.slots))
			demand, err := l.Demand(t.Context())
			require.NoError(t, err)
			assert.Equal(t, tt.demand, demand)

			hadItsTurn := false
			yielded, err := l.Yield(t.Context(), cfg, WithWaitFunc(func(Wait) {
				assert.ErrorIs(t, func() error { _, err := TryAcquire(tt.conn(tt.held, tt.slots), cfg, "same"); return err }(), ErrLocked)
				assert.NoError(t, takeTurn(t, cfg, tt.conn(tt.waits, tt.slots), waiter).Release())
				hadItsTurn = true
			}))
			require.NoError(t, err)
			assert.Equal(t, tt.yielded, yielded)
			assert.Equal(t, tt.yielded, hadItsTurn)
			assert.False(t, l.Lost())
		})
	}
}

// The ticket names the checkout as people know it, also when the host can't say
// which directory that is.
func TestInPlace_Ticket(t *testing.T) {
	cfg, _ := freeLocalLock(t, time.Second)
	ticket := JoinQueue(t.Context(), inPlace(repoDir, 1), cfg, "test")
	require.NotEmpty(t, ticket.name)
	waiting := waitingFor(t, inPlace(repoDir, 1), cfg)
	require.Len(t, waiting, 1)
	assert.Equal(t, repoDir, waiting[0].Dir)
	assert.Equal(t, repoDir+"/.", waiting[0].RealDir)
	ticket.Leave(t.Context())

	fakeCommand(t, "pwd", "exit 1")
	ticket = JoinQueue(t.Context(), inPlace(repoDir, 1), cfg, "test")
	assert.Equal(t, repoDir+"/.", ticket.run.RealDir)
}
