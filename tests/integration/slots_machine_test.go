package integration

// The machines in the host slots tests, and the rr processes they start. A
// machine is a home directory and a temp directory, which is all rr goes by: its
// config is in one and its machine token in the other.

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

	"github.com/stretchr/testify/require"
)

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
