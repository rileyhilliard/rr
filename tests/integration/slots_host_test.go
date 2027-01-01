package integration

// The stage for the host slots tests: the SSH server as a host with a lock dir
// of its own, and a git repository with worktrees to run from. The machines that
// share the host are in slots_machine_test.go.
//
// These tests run side by side, so nothing here may change this process's
// environment or a package's globals.

import (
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
