//go:build !windows

package lock

// Stops every operation on a shared host before each change it makes there, and
// either kills the command or lets another run act. Other tests have the cases
// that somebody thought of. These are for the ones that nobody did.

import (
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/lock/script"
)

// steppedClient runs commands in bash, and runs action in one of them before one
// of the changes it makes. Both count from 1.
type steppedClient struct {
	*queueScriptClient
	command, step int
	action        string
	skip          string                           // a shell condition for changes that don't count
	next          func() (exitCode int, stop bool) // instead of the command after that one
	reached       string                           // a file that's there once action has started
	commands      int
	lockDir       string // lock.dir on the host
	leftBehind    string // what the lock had in it when a command was killed
}

// eachChange calls at_step before every simple command that changes a file.
const eachChange = `set -T; steps=0
at_step() {
	said=${1//2>\/dev\/null/}; said=${said//>\/dev\/null/}; said=${said//>&2/}
	case "$said" in (mv\ *|rm\ *|mkdir\ *|touch\ *|*'>'*) ;; (*) return 0;; esac
	if %s; then return 0; fi
	steps=$((steps + 1))
	[ "$steps" = %d ] && [ ! -e %q ] || return 0
	: > %[3]q
	%s
}
trap 'at_step "$BASH_COMMAND"' DEBUG
`

func (c *steppedClient) Exec(cmd string) (stdout, stderr []byte, exitCode int, err error) {
	c.commands++
	switch {
	case c.commands == c.command:
		cmd = fmt.Sprintf(eachChange, c.skip, c.step, c.reached, c.action) + cmd
	case c.commands == c.command+1 && c.next != nil && c.wasReached():
		if code, stop := c.next(); stop {
			return nil, nil, code, nil
		}
	}
	stdout, stderr, exitCode, err = c.queueScriptClient.Exec(cmd)
	if exitCode < 0 { // ended by a signal
		exitCode = exitKilled + int(syscall.SIGKILL)
		c.leftBehind = c.lockTree()
		c.letGuardsExpire()
	}
	return stdout, stderr, exitCode, err
}

// lockTree lists the files in the lock.
func (c *steppedClient) lockTree() string {
	var files []string
	_ = filepath.WalkDir(filepath.Join(c.lockDir, "rr.lock"), func(path string, _ fs.DirEntry, err error) error {
		files = append(files, path)
		return err
	})
	return strings.Join(files, "\n")
}

// letGuardsExpire makes what a killed command left in the way look old enough to
// be passed over, which would take seconds or a minute.
func (c *steppedClient) letGuardsExpire() {
	for _, pattern := range []string{"rr.mutex.*", "rr.lock/removing.*", "rr.lock/runs/*/removing.*"} {
		guards, _ := filepath.Glob(filepath.Join(c.lockDir, pattern))
		for _, guard := range guards {
			then := time.Now().Add(-time.Hour)
			_ = os.Chtimes(guard, then, then)
		}
	}
}

func (c *steppedClient) wasReached() bool { _, err := os.Stat(c.reached); return err == nil }

// scene is a host with up to three runs that share it, or one that has all of it.
type scene struct {
	t    *testing.T
	cfg  config.LockConfig
	bash string
	dir  string // a synced directory that no run uses at first
	held map[string]*Lock
	// unlocked has the commands of the runs that 'rr unlock' says it released.
	unlocked    []string
	gaveBack    map[string][]int
	unlockedFor []unlockedFor // what each unlock of one slot released
	// unlockFailed is for an unlock that may have released runs all the same.
	unlockFailed bool
	inDir        bool // whether dir was there when a run began to work in it
}

type unlockedFor struct {
	slot     int
	released []Holding
}

// sceneSlots leaves one free beside the two runs that an operation starts with.
const sceneSlots = 5

func (s *scene) conn(dir string) *host.Connection {
	conn, client := scriptedConn(dir)
	client.shell = s.bash
	slots := sceneSlots
	conn.Host.Slots = &slots
	return conn
}

// start gives a run named name the host, if it can have it, with more slots added.
func (s *scene) start(conn *host.Connection, name string, more int, opts ...AcquireOption) {
	l, err := TryAcquire(conn, s.cfg, name, opts...)
	if err != nil {
		return
	}
	s.held[name] = l
	for range more {
		_, _, _ = l.AddSlot(s.t.Context())
	}
}

func (s *scene) release(name string) {
	_ = s.held[name].Release()
	delete(s.held, name) // whatever came of it, the run doesn't use the host any more
}

func (s *scene) unlock(conn *host.Connection, slot *int) {
	released, err := ReleaseRuns(conn, s.cfg, slot)
	s.unlockFailed = s.unlockFailed || err != nil
	if slot != nil {
		s.unlockedFor = append(s.unlockedFor, unlockedFor{*slot, released})
	}
	for _, run := range released {
		if run.Info != nil {
			s.unlocked = append(s.unlocked, run.Info.Command)
		}
	}
}

// operation is something a run does on a host where setup happened. It uses conn
// for it, which is the connection of the run "me" from the start.
type operation struct {
	name  string
	setup func(s *scene, me *host.Connection)
	do    func(s *scene, me *host.Connection)
}

func operations() []operation {
	zero, one := 0, 1
	beside := func(s *scene, _ *host.Connection) { s.start(s.conn(otherDir), "other", 1) }
	withMe := func(s *scene, me *host.Connection) { beside(s, me); s.start(me, "me", 1) }
	wholeHost := func(s *scene, me *host.Connection) { s.start(me, "me", 0, WithExclusive(true)) }
	return []operation{
		{"opens the host", func(*scene, *host.Connection) {}, func(s *scene, me *host.Connection) { s.start(me, "me", 0) }},
		{"joins", beside, func(s *scene, me *host.Connection) { s.start(me, "me", 0) }},
		{"takes another slot", func(s *scene, me *host.Connection) { beside(s, me); s.start(me, "me", 0) }, func(s *scene, _ *host.Connection) { _, _, _ = s.held["me"].AddSlot(s.t.Context()) }},
		{"gives back a slot", withMe, func(s *scene, _ *host.Connection) {
			slot, _ := s.held["me"].Slot()
			_ = s.held["me"].DropSlot(s.t.Context(), slot)
		}},
		{"leaves", withMe, func(s *scene, _ *host.Connection) { s.release("me") }},
		{"closes the host", func(s *scene, me *host.Connection) { s.start(me, "me", 1) }, func(s *scene, _ *host.Connection) { s.release("me") }},
		{"takes the whole host", func(*scene, *host.Connection) {}, wholeHost},
		{"gives back the whole host", wholeHost, func(s *scene, _ *host.Connection) { s.release("me") }},
		{"unlocks a slot", beside, func(s *scene, me *host.Connection) { s.unlock(me, &one) }},
		{"unlocks slot 0 of a run with the whole host", func(s *scene, _ *host.Connection) {
			s.start(s.conn(otherDir), "other", 0, WithExclusive(true))
		}, func(s *scene, me *host.Connection) { s.unlock(me, &zero) }},
		{"unlocks the host", beside, func(s *scene, me *host.Connection) { s.unlock(me, nil) }},
		{"cleans up a directory", withMe, func(s *scene, me *host.Connection) {
			guarded := s.held["me"].GuardRemoval(`"$1"`, `mv "$1" "$1.gone"`, 90)
			_, _, _, _ = me.Client.Exec("sh() { \"$BASH\" \"$@\"; }; set -- '" + s.dir + "'\n" + guarded)
		}},
	}
}

// What the operations do when nothing gets in their way. The tests below prove
// nothing about one that doesn't work here.
func TestEveryStep_OperationsWork(t *testing.T) {
	bash := needsBash(t)
	both := map[string][]int{"other": {0, 1}, "me": {2, 3}}
	want := map[string]map[string][]int{
		"opens the host": {"me": {0}}, "joins": {"other": {0, 1}, "me": {2}},
		"takes another slot": both, "gives back a slot": {"other": {0, 1}, "me": {3}},
		"leaves": {"other": {0, 1}}, "takes the whole host": {"me": {0}}, "cleans up a directory": both,
	}
	for _, op := range operations() {
		t.Run(op.name, func(t *testing.T) {
			s, me, _ := newScene(t, bash, op)
			op.do(s, me)
			onHost, _ := s.onHostNow()
			if want[op.name] == nil {
				assert.Empty(t, onHost)
			} else {
				assert.Equal(t, want[op.name], onHost)
			}
			_, err := os.Stat(s.dir)
			assert.Equal(t, op.name == "cleans up a directory", os.IsNotExist(err))
		})
	}
}

// newScene sets op up with a client for me that does nothing special yet.
func newScene(t *testing.T, bash string, op operation) (*scene, *host.Connection, *steppedClient) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	s := &scene{t: t, bash: bash, dir: filepath.Join(base, "synced"), held: map[string]*Lock{}, cfg: config.LockConfig{
		Enabled: true, Timeout: time.Second, Stale: 10 * time.Minute, Dir: filepath.Join(base, "locks"),
	}}
	require.NoError(t, os.MkdirAll(s.dir, 0o755))
	require.NoError(t, os.MkdirAll(s.cfg.Dir, 0o755))
	me := s.conn(repoDir)
	client := &steppedClient{skip: "false", queueScriptClient: me.Client.(*queueScriptClient), reached: filepath.Join(base, "reached"), lockDir: s.cfg.Dir}
	me.Client = client
	op.setup(s, me)
	client.commands = 0
	return s, me, client
}

// atEveryStep calls try for each change that op makes, until it makes no more.
// try says whether op got that far.
func atEveryStep(t *testing.T, try func(command, step int) (reached bool, commands int)) {
	t.Helper()
	steps := 0
	for command := 1; ; command++ {
		for step := 1; ; step++ {
			reached, commands := try(command, step)
			if reached {
				steps++
				continue
			}
			if commands <= command && step == 1 || commands < command {
				assert.NotZero(t, steps, "the operation changes nothing")
				return
			}
			break
		}
	}
}

// onHostNow maps the command of every run on the host to its slots.
func (s *scene) onHostNow() (runs map[string][]int, whole bool) {
	state, err := background(s.conn("/")).readHostState(s.cfg, "/", nil, true)
	require.NoError(s.t, err)
	runs = map[string][]int{}
	if state.kind == lockWhole {
		if info, err := ParseLockInfo(state.holder); err == nil {
			runs[info.Command] = []int{0}
		}
		return runs, true
	}
	for _, run := range state.runs {
		if run.info != nil {
			runs[run.info.Command] = run.slots
		}
	}
	return runs, false
}

// slotsOf is which slots a run thinks it has.
func slotsOf(l *Lock) []int {
	l.placeMu.Lock()
	defer l.placeMu.Unlock()
	if l.capacity == 0 {
		return []int{0}
	}
	return slices.Clone(l.slots)
}

// checkNobodyIsInTheWay fails the test when a run that goes on can meet another
// one in its slots. after says what happened.
func (s *scene) checkNobodyIsInTheWay(after string) {
	s.t.Helper()
	onHost, _ := s.onHostNow()
	for name, l := range s.held {
		if slices.Contains(s.unlocked, name) {
			assert.NotContains(s.t, onHost, name, after)
			continue
		}
		if s.unlockFailed && onHost[name] == nil {
			continue
		}
		assert.Subset(s.t, onHost[name], slotsOf(l), "%s: %s goes on with slots that the host doesn't have down as its own", after, name)
	}
	taken := map[int]string{}
	for _, name := range slices.Sorted(maps.Keys(onHost)) {
		for _, slot := range onHost[name] {
			assert.Empty(s.t, taken[slot], "%s: slot %d is %s's too", after, slot, name)
			taken[slot] = name
		}
	}
	for _, unlock := range s.unlockedFor {
		assert.LessOrEqual(s.t, len(unlock.released), 1, "%s: one slot is one run's", after)
		for _, run := range unlock.released {
			if run.Info != nil {
				assert.NotContains(s.t, s.gaveBack[run.Info.Command], unlock.slot, "%s: %s was released for a slot it had given back", after, run.Info.Command)
			}
		}
	}
	if s.inDir {
		assert.DirExists(s.t, s.dir, "%s: it was deleted under a run", after)
	}
}

func needsBash(t *testing.T) string {
	t.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("needs bash, which can stop before every command")
	}
	return bash
}

// The host can kill a command at any point, and then again, or others keep it
// from finding out what happened. A run must not go on with a slot that another
// one can get.
func TestEveryStep_HostKillsTheCommand(t *testing.T) {
	if testing.Short() {
		t.Skip("tries hundreds of cases")
	}
	bash := needsBash(t)
	next := map[string]func() (int, bool){
		"and the next one":     func() (int, bool) { return 137, true },
		"then it's busy":       func() (int, bool) { return script.ExitBusy, true },
		"then it can't change": func() (int, bool) { return script.ExitFailed, true },
	}
	for _, op := range operations() {
		t.Run(op.name, func(t *testing.T) {
			t.Parallel()
			seen := map[string]bool{} // what a killed command left, as the next one finds it
			atEveryStep(t, func(command, step int) (reached bool, commands int) {
				var left string
				killAt := func(how string, next func() (int, bool)) {
					s, me, client := newScene(t, bash, op)
					client.command, client.step, client.next = command, step, next
					client.action = `kill -9 $$; exit 137`
					op.do(s, me)
					client.command = 0
					if reached, commands = client.wasReached(), client.commands; reached {
						left = fmt.Sprintf("%d: %s", command, strings.ReplaceAll(client.leftBehind, client.lockDir, ""))
						s.start(s.conn(thirdDir), "stranger", sceneSlots)
						s.checkNobodyIsInTheWay(fmt.Sprintf("command %d killed at step %d%s", command, step, how))
					}
				}
				killAt("", nil)
				if reached && commands > command && !seen[left] {
					seen[left] = true
					for how, answer := range next {
						killAt(", "+how, answer)
					}
				}
				return reached, commands
			})
		})
	}
}

// Another run can act between any two steps of an operation. Afterwards the host
// has exactly the runs that think they have it, with the same slots.
func TestEveryStep_AnotherRunActs(t *testing.T) {
	if testing.Short() {
		t.Skip("tries hundreds of cases")
	}
	bash := needsBash(t)
	zero := 0
	newcomers := func(s *scene) {
		s.start(s.conn(thirdDir), "third", 0)
		s.start(s.conn("/srv/rr/fourth"), "fourth", 0)
	}
	// Those that take the mutex only wait while the operation has it, and act after
	// it as they would anyway.
	type act struct {
		takesMutex bool
		do         func(s *scene)
	}
	acts := map[string]act{
		"joins":                {true, func(s *scene) { s.start(s.conn(thirdDir), "third", 1) }},
		"takes the whole host": {false, func(s *scene) { s.start(s.conn(thirdDir), "third", 0, WithExclusive(true)) }},
		"leaves, and two join": {true, func(s *scene) {
			if s.held["other"] != nil {
				s.release("other")
			}
			newcomers(s)
		}},
		"gives back a slot, and two join": {true, func(s *scene) {
			if l := s.held["other"]; l != nil && l.Shared() {
				slot := slices.Max(slotsOf(l))
				if l.DropSlot(s.t.Context(), slot) == nil {
					s.gaveBack = map[string][]int{"other": {slot}}
				}
			}
			newcomers(s)
		}},
		"unlocks slot 0":   {true, func(s *scene) { s.unlock(s.conn(thirdDir), &zero) }},
		"unlocks the host": {false, func(s *scene) { s.unlock(s.conn(thirdDir), nil) }},
		"works in the directory": {true, func(s *scene) {
			s.start(s.conn(s.dir), "third", 0)
			_, err := os.Stat(s.dir)
			s.inDir = s.held["third"] != nil && err == nil
		}},
	}
	for _, op := range operations() {
		for name, act := range acts {
			t.Run(op.name+"/"+name, func(t *testing.T) {
				t.Parallel()
				atEveryStep(t, func(command, step int) (bool, int) {
					s, me, client := newScene(t, bash, op)
					goOn := client.reached + ".go"
					client.command, client.step = command, step
					if act.takesMutex {
						client.skip = `[ "$mutex_held" ]`
					}
					// Where the other run has to wait for this command, it goes on by itself.
					client.action = fmt.Sprintf(`tries=0; while [ ! -e %q ] && [ "$tries" -lt 150 ]; do sleep 0.01; tries=$((tries + 1)); done`, goOn)
					done := make(chan struct{})
					mine := &scene{t: s.t, cfg: s.cfg, bash: s.bash, dir: s.dir, held: maps.Clone(s.held)}
					go func() { defer close(done); op.do(mine, me) }()
					for acted := false; ; {
						select {
						case <-done:
						default:
							if !acted && client.wasReached() {
								acted = true
								act.do(s)
								assert.NoError(t, os.WriteFile(goOn, nil, 0o644))
							}
							time.Sleep(time.Millisecond)
							continue
						}
						break
					}
					reached := client.wasReached()
					if reached {
						s.merge(mine)
						after := fmt.Sprintf("command %d stopped at step %d", command, step)
						s.checkNobodyIsInTheWay(after)
						s.checkNobodyIsLeft(after)
					}
					return reached, client.commands
				})
			})
		}
	}
}

// merge adds what the operation did in its own copy of the scene.
func (s *scene) merge(mine *scene) {
	if mine.held["me"] == nil {
		delete(s.held, "me")
	} else {
		s.held["me"] = mine.held["me"]
	}
	s.unlocked = append(s.unlocked, mine.unlocked...)
	s.unlockFailed = s.unlockFailed || mine.unlockFailed
	s.unlockedFor = append(s.unlockedFor, mine.unlockedFor...)
}

// checkNobodyIsLeft fails the test when the host has a run that doesn't know.
func (s *scene) checkNobodyIsLeft(after string) {
	s.t.Helper()
	onHost, _ := s.onHostNow()
	for name, slots := range onHost {
		if l := s.held[name]; assert.NotNil(s.t, l, "%s: %s is still on the host", after, name) {
			assert.Equal(s.t, strings.Trim(fmt.Sprint(slotsOf(l)), "[]"), strings.Trim(fmt.Sprint(slots), "[]"), "%s: slots of %s", after, name)
		}
	}
}
