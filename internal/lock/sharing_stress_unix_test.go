//go:build !windows

package lock

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/lock/script"
)

// killingClient runs commands in shell, and can kill one partway. Only the shell
// dies: the command it was running goes on, as on a host.
type killingClient struct {
	*host.LocalClient
	shell     string
	killAfter time.Duration // for the next command; 0 lets it finish
	kills     *atomic.Int32
}

func (c *killingClient) Exec(cmd string) (stdout, stderr []byte, exitCode int, err error) {
	var outBuf, errBuf strings.Builder
	command := host.LocalCommand(context.Background(), c.shell, cmd)
	command.Stdout, command.Stderr = &outBuf, &errBuf
	if err := command.Start(); err != nil {
		return nil, nil, -1, err
	}
	if c.killAfter > 0 {
		killer := time.AfterFunc(c.killAfter, func() {
			if command.Process.Kill() == nil {
				c.kills.Add(1)
			}
		})
		defer killer.Stop()
		c.killAfter = 0
	}
	_ = command.Wait() // the exit code says it all
	return []byte(outBuf.String()), []byte(errBuf.String()), command.ProcessState.ExitCode(), nil
}

// occupant is a run that has the host, as the workers know it.
type occupant struct {
	dir   string
	slot  int
	slots int // the capacity it shares at; 1 for a run with the whole host
}

// roster is who has the host, kept apart from what the host itself says.
type roster struct {
	mu    sync.Mutex
	runs  []occupant
	peak  int
	total int
	wrong []string
}

// enter notes a run that got in, and what's wrong with that.
func (r *roster) enter(next occupant) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, run := range r.runs {
		switch {
		case run.slots != next.slots || next.slots == 1:
			r.wrong = append(r.wrong, fmt.Sprintf("%+v next to %+v", next, run))
		case run.slot == next.slot:
			r.wrong = append(r.wrong, fmt.Sprintf("slot of %+v also went to %+v", run, next))
		case strings.HasPrefix(run.dir+"/", next.dir+"/") || strings.HasPrefix(next.dir+"/", run.dir+"/"):
			r.wrong = append(r.wrong, fmt.Sprintf("%+v shares a directory with %+v", next, run))
		}
	}
	if len(r.runs) >= next.slots {
		r.wrong = append(r.wrong, fmt.Sprintf("%+v is one too many for %+v", next, r.runs))
	}
	r.runs = append(r.runs, next)
	r.peak, r.total = max(r.peak, len(r.runs)), r.total+1
}

func (r *roster) leave(run occupant) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.runs = slices.DeleteFunc(r.runs, func(other occupant) bool { return other == run })
}

// Many runs come and go at once, some of their commands are killed partway, some
// share the host at another value, and an older rr takes all of it now and then.
func TestSharing_UnderLoadAndKills(t *testing.T) {
	// Everyone waits this long after a kill, which would take up most of the test.
	oldGrace, oldTTL := mutexGrace, removalGuardTTL
	mutexGrace, removalGuardTTL = time.Second, 2*time.Second
	t.Cleanup(func() { mutexGrace, removalGuardTTL = oldGrace, oldTTL })
	inEachShell(t, func(t *testing.T, shell string) {
		s := newSharing(t, shell)
		var kills atomic.Int32
		var olderWants atomic.Bool
		var who roster
		deadline := time.Now().Add(5 * time.Second)
		dirs := []string{"/w/a", "/w/a/sub", "/w/b", "/w/c", "/w/ab", "/w/d"}

		asker := func() (*asker, *killingClient) {
			client := &killingClient{LocalClient: host.NewLocalClient(), shell: shell, kills: &kills}
			conn := connIn(repoDir)
			conn.Client = client
			return background(conn), client
		}
		// Most commands of a run finish. The others are killed wherever they are.
		fate := func(rng *rand.Rand) time.Duration {
			if rng.IntN(20) > 0 {
				return 0
			}
			return time.Duration(1+rng.IntN(60)) * time.Millisecond
		}

		var wg sync.WaitGroup
		for worker := range 7 {
			wg.Go(func() {
				rng := rand.New(rand.NewPCG(uint64(worker), 1))
				killFirst := worker == 0 // so that it happens at least once
				for time.Now().Before(deadline) {
					if olderWants.Load() {
						time.Sleep(10 * time.Millisecond)
						continue
					}
					slots := 3
					if rng.IntN(15) == 0 {
						slots = 2
					}
					dir := dirs[rng.IntN(len(dirs))]
					info := &LockInfo{User: fmt.Sprint(worker), PID: 1, Dir: dir}
					a, client := asker()
					client.killAfter = fate(rng)
					if killFirst {
						client.killAfter, killFirst = 5*time.Millisecond, false
					}
					killed := client.killAfter > 0
					got, result, err := a.joinShared(s.cfg, info, dir, slots, false, "")
					if result != joined || err != nil {
						assert.True(t, err == nil || killed, "join: %v", err)
						continue
					}
					run := occupant{dir, got.slots[0], slots}
					who.enter(run)
					time.Sleep(time.Duration(100+rng.IntN(300)) * time.Millisecond)
					who.leave(run)

					holder, err := info.Marshal()
					assert.NoError(t, err)
					client.killAfter = fate(rng)
					killed = client.killAfter > 0
					left, err := a.leaveShared(s.cfg, got.dir, holder)
					// A kill can leave the removal's guard, which stops everyone
					// until it has expired.
					for expired := time.Now().Add(20 * time.Second); killed && err != nil && time.Now().Before(expired); {
						_, err = a.leaveShared(s.cfg, got.dir, holder)
						left = err == nil
					}
					assert.NoError(t, err)
					assert.True(t, left || killed)
				}
			})
		}
		olderRuns := 0
		wg.Go(func() {
			older := []byte(`{"user":"older"}`)
			a, _ := asker()
			for time.Now().Before(deadline) {
				if !olderWants.Load() {
					time.Sleep(700 * time.Millisecond) // the others have the host meanwhile
					olderWants.Store(true)
				}
				taken, err := a.claimLock(s.cfg, older, "", "")
				if !assert.NoError(t, err) || !taken {
					time.Sleep(5 * time.Millisecond)
					continue
				}
				olderRuns++
				run := occupant{"/", 0, 1}
				who.enter(run)
				time.Sleep(20 * time.Millisecond)
				who.leave(run)
				removed, _, err := a.removeLockHeldBy(s.cfg, older, 0, script.IgnoreJobs)
				assert.NoError(t, err)
				assert.True(t, removed)
				olderWants.Store(false)
			}
			olderWants.Store(false)
		})
		wg.Wait()

		t.Logf("%d runs got in, %d of them older, at most %d at once, %d commands killed", who.total, olderRuns, who.peak, kills.Load())
		assert.Empty(t, who.wrong)
		assert.Greater(t, who.total-olderRuns, 5)
		assert.Greater(t, who.peak, 1)
		require.NotZero(t, kills.Load())
		for _, name := range lockEntries(t, s.cfg) {
			assert.NotEqual(t, "rr.lock", name, "someone still has the host")
		}
	})
}
