//go:build !windows

package cli

// Which of several hosts with slots a run gets, and what it holds up while it
// waits for them.

import (
	"context"
	"crypto/sha256"
	stderrors "errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/lock"
)

// poolLockDir is lock.dir on every host of a hostPool.
const poolLockDir = "/pool-lock-dir"

// hostPool is several hosts on this machine. Each has its own lock directory,
// where commands that name poolLockDir end up.
type hostPool struct {
	t     *testing.T
	root  string
	cfg   config.LockConfig
	hosts map[string]*poolHost
	asked []string // the hosts that the run under test connected to
}

type poolHost struct {
	down     atomic.Bool
	commands atomic.Int32 // how many it was asked to run
}

func newHostPool(t *testing.T, names ...string) *hostPool {
	t.Helper()
	p := &hostPool{
		t: t, root: t.TempDir(), hosts: map[string]*poolHost{},
		cfg: config.LockConfig{Enabled: true, Dir: poolLockDir, Timeout: time.Second, WaitTimeout: 20 * time.Second, Stale: 10 * time.Minute},
	}
	for _, name := range names {
		p.hosts[name] = &poolHost{}
	}
	return p
}

// poolClient runs commands on one host of a pool, until that goes down.
type poolClient struct {
	*host.LocalClient
	lockDir string
	host    *poolHost
}

func (c poolClient) Exec(cmd string) (stdout, stderr []byte, exitCode int, err error) {
	c.host.commands.Add(1)
	if c.host.down.Load() {
		return nil, nil, -1, stderrors.New("connection reset by peer")
	}
	return c.LocalClient.Exec(strings.ReplaceAll(cmd, poolLockDir, c.lockDir))
}

func (c poolClient) SendRequest(string, bool, []byte) (bool, []byte, error) {
	if c.host.down.Load() {
		return false, nil, stderrors.New("connection reset by peer")
	}
	return true, nil, nil
}

// comer is a run that wants a host.
type comer struct {
	dir       string
	slots     int // what its config gives every host
	exclusive bool
}

func (p *hostPool) connect(name string, c comer) *host.Connection {
	conn := host.NewLocalHostConnection(name, config.Host{Local: true, Dir: c.dir, Slots: &c.slots})
	conn.Client = poolClient{LocalClient: host.NewLocalClient(), lockDir: filepath.Join(p.root, name), host: p.hosts[name]}
	return conn
}

// tryJoin has another run try to take the host called name, until the test ends.
func (p *hostPool) tryJoin(name string, c comer) (*lock.Lock, error) {
	held, err := lock.TryAcquire(p.connect(name, c), p.cfg, "run in "+c.dir, lock.WithExclusive(c.exclusive))
	if err == nil {
		p.t.Cleanup(func() { _ = held.Release() })
	}
	return held, err
}

// occupy puts runs on the host called name, in this order, a second apart.
func (p *hostPool) occupy(name string, runs ...comer) []*lock.Lock {
	p.t.Helper()
	var locks []*lock.Lock
	for _, run := range runs {
		held, err := p.tryJoin(name, run)
		require.NoError(p.t, err)
		locks = append(locks, held)
		time.Sleep(time.Second) // on the test's clock
	}
	return locks
}

// letsIn checks whether a new run in a directory of its own gets in on the host
// called name, and takes it out again.
func (p *hostPool) letsIn(name string, slots int) bool {
	p.t.Helper()
	held, err := p.tryJoin(name, comer{dir: "/rr/newcomer", slots: slots})
	if err != nil {
		var refused *lock.HeldError
		require.ErrorAs(p.t, err, &refused)
		assert.Equal(p.t, lock.WaitInLine, refused.Wait.Reason)
		return false
	}
	require.NoError(p.t, held.Release())
	return true
}

// rename makes held, a run on the host called name, the run that change turns
// its info into.
func (p *hostPool) rename(name string, held *lock.Lock, change func(*lock.LockInfo)) {
	p.t.Helper()
	info := *held.Info
	change(&info)
	data, err := info.Marshal()
	require.NoError(p.t, err)
	dir := strings.ReplaceAll(held.Dir, poolLockDir, filepath.Join(p.root, name))
	require.NoError(p.t, os.WriteFile(filepath.Join(dir, "info.json"), data, 0o644))
}

// onAnotherMachine is a run that started an hour before the tests' own.
func onAnotherMachine(info *lock.LockInfo) {
	info.User, info.Hostname, info.MachineToken = "sam", "far-away", "another"
	info.Started = info.Started.Add(-time.Hour)
}

// workflow is the context of the run under test.
func (p *hostPool) workflow(c comer, mode config.LocalFallbackMode) *WorkflowContext {
	ctx := &WorkflowContext{exclusive: c.exclusive, Resolved: &config.ResolvedConfig{
		Global:  &config.GlobalConfig{},
		Project: &config.Config{Lock: p.cfg, LocalFallback: &mode},
	}}
	p.t.Cleanup(ctx.Close)
	return ctx
}

// run looks for a host for c among names.
func (p *hostPool) run(ctx *WorkflowContext, c comer, names ...string) (*findAvailableHostResult, error) {
	result, err := tryHosts(ctx, WorkflowOptions{Command: "rr test"}, names, func(name string) (*host.Connection, error) {
		p.asked = append(p.asked, name)
		return p.connect(name, c), nil
	})
	if err == nil {
		ctx.Conn, ctx.Lock = result.conn, result.lock
	}
	return result, err
}

func TestTryHosts_IdleHostThenFreeSlot(t *testing.T) {
	sharer := func(dir string) comer { return comer{dir: dir, slots: 2} }
	whole := comer{dir: "/rr/bench", slots: 2, exclusive: true}
	a, b, me := sharer("/rr/a"), sharer("/rr/b"), sharer("/rr/me")
	tests := []struct {
		name     string
		there    map[string][]comer
		comes    comer
		want     string
		wantSlot int
		asked    []string
	}{
		{"first is idle", nil, me, "one", 0, []string{"one"}},
		{"idle second beats a free slot on the first", map[string][]comer{"one": {a}}, me, "two", 0, []string{"one", "two"}},
		{"none idle, free slots on all", map[string][]comer{"one": {a}, "two": {a}, "three": {a}}, me, "one", 1, []string{"one", "two", "three"}},
		{"free slot on the first, others full", map[string][]comer{"one": {a}, "two": {a, b}, "three": {a, b}}, me, "one", 1, []string{"one", "two", "three"}},
		{"free slot only on the last", map[string][]comer{"one": {a, b}, "two": {whole}, "three": {a}}, me, "three", 1, []string{"one", "two", "three"}},
		{"its directory is in use on the first", map[string][]comer{"one": {me}, "two": {a}, "three": {a}}, me, "two", 1, []string{"one", "two", "three"}},
		{"first is shared at other slots", map[string][]comer{"one": {{dir: "/rr/a", slots: 4}}, "two": {a}, "three": {a}}, me, "two", 1, []string{"one", "two", "three"}},
		{"exclusive run passes a free slot for an idle host", map[string][]comer{"one": {a}, "two": {a}}, whole, "three", 0, []string{"one", "two", "three"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				withStructuredOutput(t)
				p := newHostPool(t, "one", "two", "three")
				for name, runs := range tt.there {
					p.occupy(name, runs...)
				}

				var result *findAvailableHostResult
				var err error
				events := captureStderr(t, func() {
					result, err = p.run(p.workflow(tt.comes, config.LocalFallbackNever), tt.comes, "one", "two", "three")
				})

				require.NoError(t, err)
				assert.Equal(t, tt.want, result.conn.Name)
				slot, _ := result.lock.Slot()
				assert.Equal(t, tt.wantSlot, slot)
				assert.Equal(t, tt.asked, p.asked, "hosts after the first idle one are left alone")
				assert.Empty(t, events, "it had nothing to wait for")
			})
		})
	}
}

// The second pass only asks a host where the run could have had a slot.
func TestTryHosts_DoesNotAskAgainInVain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		withStructuredOutput(t)
		names := []string{"full", "whole", "other slots", "same directory", "last"}
		p := newHostPool(t, names...)
		me, a, b := comer{dir: "/rr/me", slots: 2}, comer{dir: "/rr/a", slots: 2}, comer{dir: "/rr/b", slots: 2}
		for name, runs := range map[string][]comer{
			"full": {a, b}, "whole": {{dir: "/rr/a", slots: 2, exclusive: true}}, "other slots": {{dir: "/rr/a", slots: 4}},
			"same directory": {me}, "last": {a, b},
		} {
			for _, held := range p.occupy(name, runs...) {
				p.rename(name, held, onAnotherMachine) // or the run waits for it, which asks again
			}
		}
		commands := func() map[string]int32 {
			counts := map[string]int32{}
			for _, name := range names[:len(names)-1] {
				counts[name] = p.hosts[name].commands.Load()
			}
			return counts
		}
		var afterFirstPass map[string]int32
		ctx := p.workflow(me, config.LocalFallbackAlways)

		var result *findAvailableHostResult
		var err error
		captureStderr(t, func() {
			result, err = tryHosts(ctx, WorkflowOptions{Command: "rr test"}, names, func(name string) (*host.Connection, error) {
				afterFirstPass = commands()
				return p.connect(name, me), nil
			})
		})

		require.NoError(t, err)
		assert.Equal(t, host.LocalReasonAllHostsLocked, result.conn.LocalReason)
		assert.Equal(t, afterFirstPass, commands())
	})
}

// A host can stop answering after the first pass. The run goes on without it.
func TestTryHosts_HostGoneBeforeTheSecondPass(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		withStructuredOutput(t)
		p := newHostPool(t, "one", "two")
		me := comer{dir: "/rr/me", slots: 2}
		p.occupy("one", comer{dir: "/rr/a", slots: 2})
		p.occupy("two", comer{dir: "/rr/a", slots: 2})
		ctx := p.workflow(me, config.LocalFallbackNever)

		var result *findAvailableHostResult
		var err error
		events := captureStderr(t, func() {
			result, err = tryHosts(ctx, WorkflowOptions{Command: "rr test"}, []string{"one", "two"}, func(name string) (*host.Connection, error) {
				p.hosts["one"].down.Store(name == "two")
				return p.connect(name, me), nil
			})
		})

		require.NoError(t, err)
		ctx.Conn, ctx.Lock = result.conn, result.lock
		assert.Equal(t, "two", result.conn.Name)
		skipped := eventsWith(parseEvents(t, events), "connect", "warn")
		require.Len(t, skipped, 1)
		assert.Equal(t, "one", skipped[0].Host)
		require.Len(t, result.hostsState, 2)
		assert.Error(t, result.hostsState[0].lockErr)
		assert.Nil(t, result.hostsState[0].conn)
	})
}

// An exclusive run waits for a shared host to empty, and its messages say why it
// didn't take the free slot.
func TestTryHosts_ExclusiveRunWaitsForSharedHosts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		withStructuredOutput(t)
		p := newHostPool(t, "one", "two")
		p.occupy("one", comer{dir: "/rr/a", slots: 3})
		p.occupy("two", comer{dir: "/rr/a", slots: 3}, comer{dir: "/rr/b", slots: 3})
		bench := comer{dir: "/rr/bench", slots: 3, exclusive: true}

		var err error
		stderr := captureStderr(t, func() {
			_, err = p.run(p.workflow(bench, config.LocalFallbackNever), bench, "one", "two")
		})

		require.Error(t, err)
		assert.True(t, errors.IsCode(err, errors.ErrLock), "got %v", err)
		assert.Contains(t, err.Error(), "All hosts are locked - timed out after 20s")
		assert.Contains(t, err.Error(), "one to be empty, because this run needs all of it and others share its 3 slots: 'run in /rr/a'")
		assert.Contains(t, err.Error(), "two to be empty, because this run needs all of it and others share its 3 slots: 'run in /rr/a'")
		waiting := eventsWith(parseEvents(t, stderr), "connect", "waiting")
		require.Len(t, waiting, 1)
		assert.Equal(t, []any{
			map[string]any{"host": "one", "reason": "exclusive", "slots": 3.0},
			map[string]any{"host": "two", "reason": "exclusive", "slots": 3.0},
		}, waiting[0].Details["hosts"])
		var holders [][]any
		for _, h := range waiting[0].Details["holders"].([]any) {
			holder := h.(map[string]any)
			holders = append(holders, []any{holder["host"], holder["command"], holder["held_slots"]})
		}
		assert.Equal(t, [][]any{
			{"one", "run in /rr/a", []any{0.0}},
			{"two", "run in /rr/a", []any{0.0}},
			{"two", "run in /rr/b", []any{1.0}},
		}, holders)
	})
}

// waitInBackground starts c's wait for names and returns once it has asked each
// of them and pauses. stop ends the wait and returns its error.
func (p *hostPool) waitInBackground(c comer, names ...string) (stop func() error) {
	ctx := p.workflow(c, config.LocalFallbackNever)
	ctx.Resolved.Project.Lock.WaitTimeout = time.Hour
	ctx.ctx, ctx.cancel = context.WithCancel(p.t.Context())
	outcome := make(chan error, 1)
	go func() {
		_, err := p.run(ctx, c, names...)
		outcome <- err
	}()
	synctest.Wait()
	return func() error {
		ctx.cancel()
		return <-outcome
	}
}

// nextRound lets a waiting run ask every host again.
func nextRound() {
	time.Sleep(hostRetryInterval)
	synctest.Wait()
}

// A run that needs an empty host holds up new runs on one host, the one that
// will be empty soonest as far as anyone can tell. If that drops out it holds up
// another.
func TestRoundRobinWait_RunThatNeedsAnEmptyHostHoldsUpOne(t *testing.T) {
	tests := []struct {
		name  string
		comes comer
	}{
		{"exclusive", comer{dir: "/rr/me", slots: 4, exclusive: true}},
		{"shares at other slots", comer{dir: "/rr/me", slots: 2}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				withStructuredOutput(t)
				p := newHostPool(t, "one", "two", "three")
				a, b := comer{dir: "/rr/a", slots: 4}, comer{dir: "/rr/b", slots: 4}
				p.occupy("one", a, b)
				p.occupy("two", a)
				p.occupy("three", a)
				letIn := func() (names []string) {
					for _, name := range []string{"one", "two", "three"} {
						if !p.hosts[name].down.Load() && p.letsIn(name, 4) {
							names = append(names, name)
						}
					}
					return names
				}

				captureStderr(t, func() {
					stop := p.waitInBackground(tt.comes, "one", "two", "three")
					assert.Equal(t, []string{"one", "three"}, letIn(), "it counts on two")

					p.hosts["two"].down.Store(true)
					nextRound() // it finds out that two is gone
					nextRound() // and has told three
					assert.Equal(t, []string{"one"}, letIn(), "it counts on three now")

					assert.True(t, errors.IsCode(stop(), errors.ErrInterrupted))
				})
			})
		})
	}
}

// A run that shares waits for a slot on every host, so no later run may take one
// from it anywhere.
func TestRoundRobinWait_SharingRunKeepsItsTurnEverywhere(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		withStructuredOutput(t)
		p := newHostPool(t, "one", "two")
		a, b := comer{dir: "/rr/a", slots: 2}, comer{dir: "/rr/b", slots: 2}
		one, two := p.occupy("one", a, b), p.occupy("two", a, b)

		captureStderr(t, func() {
			stop := p.waitInBackground(comer{dir: "/rr/me", slots: 2}, "one", "two")
			require.NoError(t, one[0].Release())
			require.NoError(t, two[0].Release())
			assert.False(t, p.letsIn("one", 2))
			assert.False(t, p.letsIn("two", 2))

			nextRound()
			assert.NoError(t, stop(), "it got a slot")
		})
		assert.Equal(t, []string{"one", "two"}, p.asked)
	})
}

// The message of a run that gave up is about the runs that had the hosts then,
// not about those it found at first.
func TestRoundRobinWait_NamesTheLatestHolders(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		withStructuredOutput(t)
		p := newHostPool(t, "one", "two")
		p.cfg.WaitTimeout = time.Minute
		p.occupy("one", comer{dir: "/rr/a", slots: 1})
		held := p.occupy("two", comer{dir: "/rr/a", slots: 1})[0]
		me := comer{dir: "/rr/me", slots: 1}
		ctx := p.workflow(me, config.LocalFallbackNever)
		outcome := make(chan error, 1)

		captureStderr(t, func() {
			go func() {
				_, err := p.run(ctx, me, "one", "two")
				outcome <- err
			}()
			synctest.Wait()
			p.rename("two", held, func(info *lock.LockInfo) {
				onAnotherMachine(info)
				info.Command = "make lint"
			})
			err := <-outcome
			require.True(t, errors.IsCode(err, errors.ErrLock), "got %v", err)
			assert.Contains(t, err.Error(), "Locked hosts: [one (held by 'run in /rr/a' held by")
			assert.Contains(t, err.Error(), "two (held by 'make lint' held by sam@far-away")
		})
	})
}

// standInLine puts ticket in the queue of the host called name.
func (p *hostPool) standInLine(name, ticket string) {
	p.t.Helper()
	queue := filepath.Join(p.root, name, "rr.queue")
	require.NoError(p.t, os.MkdirAll(queue, 0o755))
	require.NoError(p.t, os.WriteFile(filepath.Join(queue, ticket), nil, 0o644))
}

// Hosts that are free for a moment, while another run is next on them, are as
// good as locked. Where no host has slots, what the run says about that is what
// it said before there were any, to the byte.
func TestTryHosts_AnotherRunIsNextOnHostsWithoutSlots(t *testing.T) {
	me := comer{dir: "/rr/me", slots: 1}
	resumes := fmt.Sprintf("9999999999-1-aaaaaaaa-r%x", sha256.Sum256([]byte(me.dir)))[:len("9999999999-1-aaaaaaaa-r")+8]
	const advice = ". Run it again later, or raise lock.wait_timeout to wait longer. 'rr ps' shows who holds each host."
	for name, ticket := range map[string]string{"a run ahead in line": "1000000000-1-other", "a run that comes back to its directory": resumes} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				withStructuredOutput(t)
				p := newHostPool(t, "one", "two")
				p.standInLine("one", ticket)
				p.standInLine("two", ticket)
				unnamed := []any{map[string]any{"host": "one"}, map[string]any{"host": "two"}}

				var err error
				stderr := captureStderr(t, func() {
					_, err = p.run(p.workflow(me, config.LocalFallbackNever), me, "one", "two")
				})
				gaveUp := ErrorToJSON(err)
				assert.Equal(t, "LOCK_HELD", gaveUp.Code)
				assert.Equal(t, "All hosts are locked - timed out after 20s", gaveUp.Message)
				assert.Equal(t, "Locked hosts: [one (held by unknown) two (held by unknown)]"+advice, gaveUp.Suggestion)
				waiting := eventsWith(parseEvents(t, stderr), "connect", "waiting")
				require.Len(t, waiting, 1)
				assert.Equal(t, map[string]any{
					"message": "All hosts locked; waiting up to 20s", "holders": unnamed, "wait_timeout_s": 20.0,
				}, waiting[0].Details)

				p.standInLine("one", ticket) // or it has expired meanwhile
				p.standInLine("two", ticket)
				ctx := p.workflow(me, config.LocalFallbackAlways)
				stderr = captureStderr(t, func() { _, err = p.run(ctx, me, "one", "two") })
				require.NoError(t, err)
				fellBack := eventsWith(parseEvents(t, stderr), "connect", "warn")
				require.Len(t, fellBack, 1)
				assert.Equal(t, unnamed, fellBack[0].Details["holders"])
				assert.Equal(t, []lockHolderDetail{{Host: "one"}, {Host: "two"}}, ctx.ResultDetails["fallback"].(fallbackDetail).Holders)
			})
		})
	}
}

// Where hosts have slots, the run says that it's only the line that it waits for.
func TestTryHosts_AnotherRunIsNextOnHostsWithSlots(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		withStructuredOutput(t)
		p := newHostPool(t, "one", "two")
		me := comer{dir: "/rr/me", slots: 4}
		p.standInLine("one", "1000000000-1-other")
		p.standInLine("two", "1000000000-1-other")

		stderr := captureStderr(t, func() {
			_, err := p.run(p.workflow(me, config.LocalFallbackNever), me, "one", "two")
			assert.True(t, errors.IsCode(err, errors.ErrLock), "got %v", err)
		})

		waiting := eventsWith(parseEvents(t, stderr), "connect", "waiting")
		require.Len(t, waiting, 1)
		assert.Equal(t, map[string]any{
			"message": "Waiting up to 20s for its turn on one, because a run (pid 1) is ahead in line and needs the host to itself; or its turn on two, because a run (pid 1) is ahead in line and needs the host to itself",
			"holders": []any{},
			"hosts": []any{
				map[string]any{"host": "one", "reason": "line", "slots": 4.0},
				map[string]any{"host": "two", "reason": "line", "slots": 4.0},
			},
			"wait_timeout_s": 20.0,
		}, waiting[0].Details)
	})
}

// A host without slots still counts as the last run's while the next one in line
// hasn't taken it.
func TestRoundRobinWait_HostBetweenTwoRuns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		withStructuredOutput(t)
		p := newHostPool(t, "one", "two")
		me := comer{dir: "/rr/me", slots: 1}
		p.occupy("one", comer{dir: "/rr/a", slots: 1})
		last := p.occupy("two", comer{dir: "/rr/b", slots: 1})[0]
		p.standInLine("two", "1000000000-1-other")
		outcome := make(chan error, 1)

		captureStderr(t, func() {
			go func() {
				_, err := p.run(p.workflow(me, config.LocalFallbackNever), me, "one", "two")
				outcome <- err
			}()
			synctest.Wait()
			require.NoError(t, last.Release())
			err := <-outcome
			require.True(t, errors.IsCode(err, errors.ErrLock), "got %v", err)
			assert.Contains(t, err.Error(), "Locked hosts: [one (held by 'run in /rr/a' held by")
			assert.Contains(t, err.Error(), " two (held by 'run in /rr/b' held by")
		})
	})
}

// With local_fallback: always a run waits first when one of the runs it waits
// for is from this machine, whichever of them that is.
func TestTryHosts_FallbackLooksAtEveryHolder(t *testing.T) {
	tests := []struct {
		name  string
		ours  bool // the run that came last is from this machine
		waits bool
	}{
		{"the latest run is from here", true, true},
		{"all are from elsewhere", false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				withStructuredOutput(t)
				p := newHostPool(t, "one", "two")
				runs := p.occupy("one", comer{dir: "/rr/a", slots: 2}, comer{dir: "/rr/b", slots: 2})
				p.rename("one", runs[0], onAnotherMachine)
				if !tt.ours {
					p.rename("one", runs[1], onAnotherMachine)
				}
				me := comer{dir: "/rr/me", slots: 2}

				var result *findAvailableHostResult
				var err error
				stderr := captureStderr(t, func() {
					result, err = p.run(p.workflow(me, config.LocalFallbackAlways), me, "one")
				})

				require.NoError(t, err)
				assert.Equal(t, host.LocalReasonAllHostsLocked, result.conn.LocalReason)
				events := parseEvents(t, stderr)
				assert.Equal(t, tt.waits, len(eventsWith(events, "connect", "waiting")) == 1)
				fellBack := eventsWith(events, "connect", "warn")
				require.Len(t, fellBack, 1)
				assert.Len(t, fellBack[0].Details["holders"], 2)
			})
		})
	}
}

// A run from this machine keeps another one from falling back to it, also when a
// run from elsewhere has been on the local host for longer.
func TestMachineBusy_AnyRunOnASharedLocalHost(t *testing.T) {
	lockCfg := config.LockConfig{Enabled: true, Stale: 10 * time.Minute, Dir: filepath.Join(t.TempDir(), "locks")}
	slots := 2
	dev := config.Host{Local: true, Slots: &slots}
	ctx := &WorkflowContext{Resolved: &config.ResolvedConfig{Global: &config.GlobalConfig{Hosts: map[string]config.Host{"dev": dev}}}}
	join := func(dir string) *lock.Lock {
		dev.Dir = dir
		held, err := lock.TryAcquire(host.NewLocalHostConnection("dev", dev), lockCfg, "run in "+dir)
		require.NoError(t, err)
		t.Cleanup(func() { _ = held.Release() })
		return held
	}
	assert.False(t, machineBusy(ctx, lockCfg))

	visitor := *join("/rr/a").Info
	onAnotherMachine(&visitor)
	data, err := visitor.Marshal()
	require.NoError(t, err)
	runs, err := filepath.Glob(filepath.Join(lock.LockDir(lockCfg), "runs", "*", "info.json"))
	require.NoError(t, err)
	require.Len(t, runs, 1)
	require.NoError(t, os.WriteFile(runs[0], data, 0o644))
	join("/rr/b")

	assert.True(t, machineBusy(ctx, lockCfg))
}
