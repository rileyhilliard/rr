package integration

// The stage for the host slots tests: the SSH server as a host with a lock dir
// of its own, a git repository with worktrees to run from, and several machines
// that share the host. A machine is a home directory and a temp directory, which
// is all rr goes by: its config is in one and its machine token in the other.
//
// These tests run side by side, so nothing here may change this process's
// environment or a package's globals.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	gosync "sync"
	"testing"
	"time"

	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/pkg/sshutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// slotPatience is how long a test waits for one thing to happen. A waiting run
// looks every 2s, and may have several others ahead of it.
const slotPatience = 60 * time.Second

// slotHost is the test server as one test sees it.
type slotHost struct {
	*testing.T
	conn *host.Connection // the test's own view of the host, apart from every rr
	base string           // the test's directory on the host
	repo string           // the main checkout on this machine
	runs []*slotRun       // every rr started in the test
}

// newSlotHost sets the host up, and a repository whose .rr.yaml has projectYAML
// in it, where JOB is how to run slotJobScript. The test goes on beside the
// others that call this.
func newSlotHost(t *testing.T, projectYAML string) *slotHost {
	t.Helper()
	RequireSSH(t)
	t.Parallel()
	conn := observeSlotHost(t)
	h := &slotHost{T: t, conn: conn, base: fmt.Sprintf("/tmp/rr-slots-%d", time.Now().UnixNano())}
	h.exec("mkdir -p %s/src && : >%s/journal", h.base, h.base)
	t.Cleanup(func() { CleanupRemoteDir(t, conn, h.base) })
	CreateRemoteFile(t, conn, h.base+"/job", slotJobScript)

	h.repo = filepath.Join(t.TempDir(), "app")
	require.NoError(t, os.Mkdir(h.repo, 0o755))
	config := fmt.Sprintf("version: 1\nhost: box\nlock: {dir: %s/locks}\n%s",
		h.base, strings.ReplaceAll(projectYAML, "JOB", "sh "+h.base+"/job"))
	require.NoError(t, os.WriteFile(filepath.Join(h.repo, ".rr.yaml"), []byte(config), 0o644))
	h.git("init", "-q")
	h.git("add", ".rr.yaml")
	h.git("-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "commit", "-qm", "start")
	return h
}

var slotObserverDial gosync.Mutex

// observeSlotHost opens the test's own connection. The host key check is a
// global, so only one test at a time may switch it off.
func observeSlotHost(t *testing.T) *host.Connection {
	t.Helper()
	slotObserverDial.Lock()
	defer slotObserverDial.Unlock()
	strict := sshutil.StrictHostKeyChecking
	sshutil.StrictHostKeyChecking = false
	defer func() { sshutil.StrictHostKeyChecking = strict }()
	client, err := sshutil.Dial(GetTestSSHHost(), 10*time.Second)
	require.NoError(t, err)
	t.Cleanup(func() { client.Close() })
	return &host.Connection{Name: "box", Client: client}
}

// exec runs a command on the host and returns what it prints.
func (h *slotHost) exec(format string, args ...any) string {
	h.Helper()
	command := fmt.Sprintf(format, args...)
	stdout, stderr, exitCode, err := h.conn.Client.Exec(command)
	require.NoError(h, err, command)
	require.Zero(h, exitCode, "%s: %s", command, stderr)
	return string(stdout)
}

func (h *slotHost) git(args ...string) {
	h.Helper()
	out, err := exec.Command("git", append([]string{"-C", h.repo}, args...)...).CombinedOutput()
	require.NoError(h, err, "git %v: %s", args, out)
}

// worktree adds a linked worktree and returns where it is. It syncs to
// src/app@<name> on the host.
func (h *slotHost) worktree(name string) string {
	h.Helper()
	dir := filepath.Join(filepath.Dir(h.repo), name)
	h.git("worktree", "add", "-q", "-b", name, dir)
	return dir
}

// job is the command line of a slotJobScript called name.
func (h *slotHost) job(name string) string {
	return fmt.Sprintf("sh %s/job %s", h.base, name)
}

// jobs reads the journal.
func (h *slotHost) jobs() []*slotJob {
	h.Helper()
	jobs, err := parseSlotJournal(h.exec("cat %s/journal", h.base))
	require.NoError(h, err)
	return jobs
}

// find returns the job called name, or nil when it hasn't started.
func (h *slotHost) find(name string) *slotJob {
	h.Helper()
	for _, job := range h.jobs() {
		if job.name == name {
			return job
		}
	}
	return nil
}

// waitStarted waits until each of these jobs runs on the host and returns them.
func (h *slotHost) waitStarted(names ...string) []*slotJob {
	h.Helper()
	started := make([]*slotJob, len(names))
	for i, name := range names {
		h.eventually(func() bool { started[i] = h.find(name); return started[i] != nil }, name+" never started")
	}
	return started
}

// finish lets these jobs end.
func (h *slotHost) finish(names ...string) {
	h.Helper()
	for _, name := range names {
		h.exec("mkdir -p %[1]s/$(dirname go.%[2]s) && : >%[1]s/go.%[2]s", h.base, name)
	}
}

// eventually polls from the test's goroutine, so that done can stop the test.
func (h *slotHost) eventually(done func() bool, what string) {
	h.Helper()
	for deadline := time.Now().Add(slotPatience); !done(); time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			h.failWith(what)
		}
	}
}

// failWith ends the test with how the host looks and what every rr has said.
func (h *slotHost) failWith(what string) {
	h.Helper()
	var state strings.Builder
	state.WriteString(h.exec("cat %[1]s/journal; ls -lR %[1]s/locks 2>&1 || :", h.base))
	for _, run := range h.runs {
		fmt.Fprintf(&state, "\nrr %v, exited: %t\n%s", run.args, run.hasExited(), run.stderr.String())
	}
	require.FailNow(h, what, "on the host:\n%s", state.String())
}

// letWaitersTry returns once every run in line has looked at the host at least
// twice more. A run that breaks the rules has had its chance to start by then.
func (h *slotHost) letWaitersTry() {
	h.Helper()
	queue := h.base + "/locks/rr.queue"
	for range 2 {
		// A look refreshes the run's ticket. Ten seconds old is still alive.
		h.exec(`for t in %s/*; do [ ! -e "$t" ] || touch -c -d "@$(($(date +%%s) - 10))" "$t"; done`, queue)
		h.eventually(func() bool {
			return h.exec(`for t in %s/*; do [ ! -e "$t" ] || [ "$(stat -c %%Y "$t")" -gt "$(($(date +%%s) - 9))" ] || echo old; done`, queue) == ""
		}, "a waiting run stopped looking at the host")
	}
}

// alive reports whether the command of a job that started still runs.
func (h *slotHost) alive(name string) bool {
	h.Helper()
	job := h.find(name)
	require.NotNil(h, job)
	return h.exec(`case "$(ps -o stat= -p %s)" in (''|Z*) ;; (*) echo yes;; esac`, job.pid) != ""
}

// silence makes the lock of the run in src/<dir> look as if its heartbeat had
// stopped long ago. The real thing takes lock.stale, a minute at the least.
func (h *slotHost) silence(dir string) {
	h.Helper()
	touched := h.exec(`for d in %[1]s/locks/rr.lock/runs/*/; do
  if [ "$(cat "$d/dir")" = %[1]s/src/%[2]s ]; then touch -c -t 202001010000 "$d/info.json" && echo yes; fi
done`, h.base, dir)
	require.Equal(h, "yes\n", touched, "no run has %s", dir)
}

// requireSlotsKept checks the whole journal, and returns its jobs by name.
func (h *slotHost) requireSlotsKept() map[string]*slotJob {
	h.Helper()
	jobs := h.jobs()
	require.Empty(h, slotViolations(jobs), "journal:\n%s", h.exec("cat %s/journal", h.base))
	byName := make(map[string]*slotJob, len(jobs))
	for _, job := range jobs {
		byName[job.name] = job
	}
	return byName
}

// requireHostFree checks that the runs left no lock and no place in line.
func (h *slotHost) requireHostFree() {
	h.Helper()
	assert.Empty(h, h.exec("ls -d %[1]s/rr.lock %[1]s/rr.queue/* 2>/dev/null || :", h.base+"/locks"))
}

// slotMachine is a machine that uses the host.
type slotMachine struct {
	host *slotHost
	bin  string
	home string
	env  []string
}

// machine adds one that runs this rr and has `slots: n` for the host, or no
// slots key when n is 0.
func (h *slotHost) machine(slots int) *slotMachine {
	h.Helper()
	settings := ""
	if slots > 0 {
		settings = fmt.Sprintf(", slots: %d", slots)
	}
	return h.newMachine(buildRRBinary(h.T), h.base+"/src/${PROJECT}", settings)
}

// machineInDir is machine with another directory for the host.
func (h *slotHost) machineInDir(slots int, dir string) *slotMachine {
	h.Helper()
	return h.newMachine(buildRRBinary(h.T), dir, fmt.Sprintf(", slots: %d", slots))
}

// oldMachine adds one that still has the last rr without slots.
func (h *slotHost) oldMachine() *slotMachine {
	h.Helper()
	return h.newMachine(buildRRWithoutSlots(h.T), h.base+"/src/${PROJECT}", "")
}

func (h *slotHost) newMachine(bin, dir, settings string) *slotMachine {
	h.Helper()
	home := h.TempDir()
	for _, sub := range []string{".ssh", ".rr", "tmp"} {
		require.NoError(h, os.Mkdir(filepath.Join(home, sub), 0o700))
	}
	seedKnownHosts(h.T, home)
	sshHost, sshPort := parseHostPort(GetTestSSHHost())
	writeSSHConfig(h.T, filepath.Join(home, ".ssh", "config"), slotHostAlias, sshHost, sshPort)
	config := fmt.Sprintf("version: 1\nhosts:\n  box: {ssh: [%s], dir: '%s'%s}\n", slotHostAlias, dir, settings)
	require.NoError(h, os.WriteFile(filepath.Join(home, ".rr", "config.yaml"), []byte(config), 0o644))
	return &slotMachine{host: h, bin: bin, home: home, env: append(os.Environ(),
		"HOME="+home,
		"TMPDIR="+filepath.Join(home, "tmp"),
		"SSH_AUTH_SOCK=", // the test's key is enough, and an agent may ask its user
		"RR_NO_UPDATE_CHECK=1",
	)}
}

// slotHostAlias is what the machines' ssh configs call the test server.
const slotHostAlias = "rr-slots-test"

// writeSSHConfig writes an ssh config that has alias for the test server.
func writeSSHConfig(t *testing.T, path, alias, sshHost, sshPort string) {
	t.Helper()
	config := fmt.Sprintf("Host %s\n  HostName %s\n  User %s\n  IdentityFile %s\n  IdentitiesOnly yes\n",
		alias, sshHost, GetTestSSHUser(), GetTestSSHKey())
	if sshPort != "" {
		config += fmt.Sprintf("  Port %s\n", sshPort)
	}
	config += "  StrictHostKeyChecking no\n  UserKnownHostsFile /dev/null\n"
	require.NoError(t, os.WriteFile(path, []byte(config), 0o600))
}

// slotRun is an rr process.
type slotRun struct {
	host           *slotHost
	args           []string
	cmd            *exec.Cmd
	stdout, stderr lockedBuffer
	exited         chan struct{} // closed once it's gone
}

// loginTurns limits how many rr processes log in at once. sshd turns new
// connections away at random while more than ten haven't logged in yet
// (MaxStartups), and these tests would get there together.
var loginTurns = make(chan struct{}, 4)

// start runs rr in dir, without waiting for it.
func (m *slotMachine) start(dir string, args ...string) *slotRun {
	h := m.host
	h.Helper()
	r := &slotRun{host: h, args: args, cmd: exec.Command(m.bin, args...), exited: make(chan struct{})}
	r.cmd.Dir, r.cmd.Env = dir, m.env
	r.cmd.Stdout, r.cmd.Stderr = &r.stdout, &r.stderr
	loginTurns <- struct{}{}
	if err := r.cmd.Start(); err != nil {
		<-loginTurns
		require.NoError(h, err)
	}
	go func() {
		defer close(r.exited)
		_ = r.cmd.Wait() // ProcessState has the exit code
	}()
	go func() {
		for !r.hasLoggedIn() && !r.hasExited() {
			time.Sleep(20 * time.Millisecond)
		}
		<-loginTurns
	}()
	h.Cleanup(r.kill)
	h.runs = append(h.runs, r)
	return r
}

// startJob runs the job called name in dir with `rr run`.
func (m *slotMachine) startJob(dir, name string, flags ...string) *slotRun {
	m.host.Helper()
	return m.start(dir, append(append([]string{"run"}, flags...), m.host.job(name))...)
}

// kill ends the rr process as a crash would, whatever state it's in.
func (r *slotRun) kill() {
	_ = r.cmd.Process.Kill() // fails only when it's gone already
	<-r.exited
}

// wait waits for rr to end and returns its exit code.
func (r *slotRun) wait() int {
	r.host.Helper()
	select {
	case <-r.exited:
	case <-time.After(slotPatience):
		r.host.failWith(fmt.Sprintf("rr %v is still going", r.args))
	}
	return r.cmd.ProcessState.ExitCode()
}

// requireSuccess waits for rr to end well.
func (r *slotRun) requireSuccess() {
	r.host.Helper()
	require.Zero(r.host, r.wait(), "rr %v\n%s\n%s", r.args, r.stdout.String(), r.stderr.String())
}

// slotEvent is the part of rr's events on stderr that the tests look at.
type slotEvent struct {
	Phase   string `json:"phase"`
	Status  string `json:"status"`
	Details struct {
		Reason   string `json:"reason"`
		LockLost bool   `json:"lock_lost"`
	} `json:"details"`
}

// events returns what rr has reported so far.
func (r *slotRun) events() []slotEvent {
	var events []slotEvent
	for _, line := range strings.Split(r.stderr.String(), "\n") {
		var event slotEvent
		if json.Unmarshal([]byte(line), &event) == nil { // the last line can still be half there
			events = append(events, event)
		}
	}
	return events
}

// waitUntilWaiting waits until rr says it's in line, and returns why it is. The
// reason is empty from an rr without slots. Whoever comes to the host after this
// is behind it in line: places are ordered by the second they were taken in.
func (r *slotRun) waitUntilWaiting() string {
	h := r.host
	h.Helper()
	reason, waits := "", false
	h.eventually(func() bool {
		for _, event := range r.events() {
			switch event.Phase + " " + event.Status {
			case "lock waiting":
				reason, waits = event.Details.Reason, true
			case "lock complete":
				if !waits {
					h.failWith(fmt.Sprintf("rr %v got the host right away", r.args))
				}
			}
		}
		if !waits && r.hasExited() {
			h.failWith(fmt.Sprintf("rr %v ended without waiting", r.args))
		}
		return waits
	}, fmt.Sprintf("rr %v never said it waits", r.args))
	h.eventually(func() bool {
		return h.exec(`for t in %s/locks/rr.queue/*-%d-*; do t=${t##*/}; [ "${t%%%%-*}" -lt "$(date +%%s)" ] && echo behind; done 2>/dev/null || :`,
			h.base, r.cmd.Process.Pid) != ""
	}, fmt.Sprintf("rr %v has no place in line", r.args))
	return reason
}

// lostItsLock reports whether rr's result says that another run took the host.
func (r *slotRun) lostItsLock() bool {
	for _, event := range r.events() {
		if event.Details.LockLost {
			return true
		}
	}
	return false
}

// hasLoggedIn reports whether rr is through with its logins for now: its own, and
// the one of rsync. A run that waits for the host syncs later.
func (r *slotRun) hasLoggedIn() bool {
	for _, event := range r.events() {
		switch event.Phase + " " + event.Status {
		case "lock waiting", "sync complete", "exec started":
			return true
		}
	}
	return false
}

func (r *slotRun) hasExited() bool {
	select {
	case <-r.exited:
		return true
	default:
		return false
	}
}

// The last rr without slots, built once per package run.
const rrWithoutSlots = "v0.32.2"

var (
	oldRROnce gosync.Once
	oldRRDir  string // removed by TestMain
	errOldRR  error
)

// buildRRWithoutSlots returns a released rr that knows nothing about slots. It
// comes from the module proxy, since CI's checkout has no tags.
func buildRRWithoutSlots(t *testing.T) string {
	t.Helper()
	oldRROnce.Do(func() {
		if oldRRDir, errOldRR = os.MkdirTemp("", "rr-old-"); errOldRR != nil {
			return
		}
		cmd := exec.Command("go", "install", "github.com/rileyhilliard/rr/cmd/rr@"+rrWithoutSlots)
		cmd.Env = append(os.Environ(), "GOBIN="+oldRRDir)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			errOldRR = errors.Join(fmt.Errorf("couldn't install rr %s", rrWithoutSlots), err, errors.New(stderr.String()))
		}
	})
	require.NoError(t, errOldRR)
	return filepath.Join(oldRRDir, "rr")
}
