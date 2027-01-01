//go:build !windows

package host

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	"github.com/rileyhilliard/rr/internal/config"
	rrerrors "github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/logins"
	"github.com/rileyhilliard/rr/pkg/sshutil"
)

// Other host tests can probe without setting up a private HOME.
func init() { logins.Default = nil }

func loginClock(t *testing.T) func(time.Duration) {
	t.Helper()
	withSSHHome(t)
	t.Setenv("TMPDIR", t.TempDir())
	var now atomic.Int64
	now.Store(time.Unix(1000, 0).UnixNano())
	logins.Default = &logins.Limiter{Now: func() time.Time { return time.Unix(0, now.Load()) }}
	t.Cleanup(func() { logins.Default = nil })
	return func(delta time.Duration) { now.Add(int64(delta)) }
}

func TestLoginProbes(t *testing.T) {
	advance := loginClock(t)
	server := startAliasServer(t, nil, nil)
	for range 2 {
		require.True(t, ProbeAll([]string{server.addr}, time.Second)[0].Success)
		advance(6 * time.Second)
	}
	for i := range 2 {
		c, _, err := ProbeAndConnect(server.addr, time.Second)
		require.NoError(t, err, "probes never count as misses")
		advance(6 * time.Second)
		require.NoError(t, c.Close())
		if i == 0 {
			_, err = Probe(server.addr, time.Second)
			require.NoError(t, err)
		}
	}
	_, _, err := ProbeAndConnect(server.addr, time.Second)
	require.ErrorIs(t, err, sshutil.ErrNoAnswer, "a probe between two misses mustn't clear the first")
	backup := startAliasServer(t, nil, nil)
	_, err = DialAliases("box", []string{server.addr, backup.addr}, DialOptions{})
	require.ErrorIs(t, err, sshutil.ErrNoAnswer, "a refusal ends the dial")
	assert.True(t, rrerrors.IsCode(err, rrerrors.ErrSSH))
	assert.Zero(t, backup.connections.Load(), "a refusal ends the dial")
	results := ProbeAll([]string{server.addr, backup.addr}, time.Second)
	for _, r := range results {
		assert.ErrorIs(t, r.Error, sshutil.ErrNoAnswer)
	}
	assert.EqualValues(t, 5, server.connections.Load())
	assert.Zero(t, backup.connections.Load())
}

func TestLoginBeforeAuthentication(t *testing.T) {
	advance := loginClock(t)
	bad := startAliasServer(t, nil, func() error { return errors.New("key refused") })
	logins.Default.Wait = func(context.Context, time.Duration) error { return errors.New("unexpected pacing") }
	for _, alias := range []string{refusedAddress(t), bad.addr} {
		for range 21 {
			_, _, err := ProbeAndConnect(alias, time.Second)
			require.Error(t, err)
			require.NotErrorIs(t, err, sshutil.ErrNoAnswer)
			require.NotContains(t, err.Error(), "waiting to log in")
		}
	}
	require.EqualValues(t, 21, bad.logins.Load())

	// Hold authentication at the server as if waiting for an agent signature.
	var started sync.WaitGroup
	started.Add(2)
	unblock := make(chan struct{})
	release := sync.OnceFunc(func() { close(unblock) })
	var count atomic.Int32
	slow := startAliasServer(t, nil, func() error {
		if count.Add(1) <= 2 {
			started.Done()
			<-unblock
		}
		return nil
	})
	defer release()
	done := make(chan error, 2)
	for range 2 {
		go func() {
			c, _, err := ProbeAndConnect(slow.addr, time.Second)
			if err == nil {
				err = c.Close()
			}
			done <- err
		}()
	}
	within(t, 5*time.Second, started.Wait)
	advance(10 * time.Second)
	_, err := Probe(slow.addr, time.Second)
	require.NoError(t, err, "an unfinished authentication isn't a login")
	release()
	for range 2 {
		require.NoError(t, <-done)
	}
}

func TestLoginPacedAlias(t *testing.T) {
	advance := loginClock(t)
	first := startAliasServer(t, nil, nil)
	second := startAliasServer(t, nil, nil)
	for range 20 {
		_, err := Probe(first.addr, time.Second)
		require.NoError(t, err)
	}
	logins.Default.Wait = func(_ context.Context, d time.Duration) error {
		assert.Equal(t, 3*time.Second, d)
		advance(d)
		return nil
	}
	win := dialWinner(t, []string{first.addr, second.addr}, DialOptions{Timeout: 5 * time.Second})
	assert.Equal(t, first.addr, win.Alias)
	assert.Zero(t, second.connections.Load())
	logins.Default.Wait = nil
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		_, _, err := probeAndConnectWhen(ctx, first.addr, 2*time.Second, 1, false, nil, nil)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.EqualValues(t, 21, first.connections.Load())
	})
}

// A host with slots gets their allowance, also after other commands used up what
// a host without them has.
func TestLoginAllowanceOfAHostWithSlots(t *testing.T) {
	loginClock(t)
	server := startAliasServer(t, nil, nil)
	paced := errors.New("has to wait")
	logins.Default.Wait = func(context.Context, time.Duration) error { return paced }
	for range 20 {
		_, err := Probe(server.addr, time.Second)
		require.NoError(t, err)
	}
	slots := 2
	for name, want := range map[string]error{"shared": nil, "single": paced} {
		h := config.Host{SSH: []string{server.addr}}
		if name == "shared" {
			h.Slots = &slots
		}
		selector := NewSelector(map[string]config.Host{name: h})
		t.Cleanup(func() { _ = selector.Close() })
		_, err := selector.Select(name)
		require.ErrorIs(t, err, want, name)
	}
}

// TestLoginChild runs in the test's own HOME, with the time the parent
// supplied. The parent can kill it at login or after the first answer.
func TestLoginChild(t *testing.T) {
	alias := os.Getenv("RR_CHILD_TEST_ALIAS")
	if alias == "" {
		return
	}
	stamp, err := strconv.ParseInt(os.Getenv("RR_CHILD_TEST_TIME"), 10, 64)
	require.NoError(t, err)
	logins.Default = &logins.Limiter{Now: func() time.Time { return time.Unix(stamp, 0) }}
	c, _, err := ProbeAndConnect(alias, 10*time.Second)
	if errors.Is(err, sshutil.ErrNoAnswer) {
		fmt.Println("refused")
		return
	}
	require.NoError(t, err)
	defer c.Close()
	fmt.Println("connected")
	_, _, _, err = c.Exec("test")
	require.NoError(t, err)
	fmt.Println("answered")
	// Stay connected so the parent can kill a healthy caller, too.
	_, _, _, err = c.Exec("hold")
	require.NoError(t, err)
}

type loginChild struct {
	cmd    *exec.Cmd
	lines  *bufio.Scanner
	stderr bytes.Buffer
}

func startLoginChild(t *testing.T, alias string, stamp int) *loginChild {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestLoginChild$")
	cmd.Env = append(os.Environ(), "RR_CHILD_TEST_ALIAS="+alias, fmt.Sprintf("RR_CHILD_TEST_TIME=%d", stamp))
	out, err := cmd.StdoutPipe()
	require.NoError(t, err)
	child := &loginChild{cmd: cmd, lines: bufio.NewScanner(out)}
	cmd.Stderr = &child.stderr
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = cmd.Process.Kill() // already dead on the success path
		if cmd.ProcessState == nil {
			_ = cmd.Wait() // reap a child killed during cleanup
		}
	})
	return child
}

func (c *loginChild) line(t *testing.T) string {
	t.Helper()
	if !c.lines.Scan() {
		err := c.cmd.Wait()
		t.Fatalf("child exited before reporting: %v, %v, %s", err, c.lines.Err(), c.stderr.String())
	}
	return c.lines.Text()
}

func (c *loginChild) kill(t *testing.T, signal syscall.Signal) {
	t.Helper()
	require.NoError(t, c.cmd.Process.Signal(signal))
	require.Error(t, c.cmd.Wait())
	assert.Equal(t, signal, c.cmd.ProcessState.Sys().(syscall.WaitStatus).Signal())
}

// A server that accepts exec but waits for permission to send the exit status.
func loginServer(t *testing.T, reply <-chan struct{}, connections *atomic.Int32) string {
	t.Helper()
	signer, err := ssh.NewSignerFromKey(newKey(t))
	require.NoError(t, err)
	cfg := &ssh.ServerConfig{NoClientAuth: true}
	cfg.AddHostKey(signer)
	return listen(t, func(c net.Conn) {
		connections.Add(1)
		defer c.Close()
		_, sessions, requests, err := ssh.NewServerConn(c, cfg)
		if err != nil {
			return // the client may be killed during the handshake
		}
		// Leave the next session unopened until the parent kills the caller.
		go ssh.DiscardRequests(requests)
		if session, ok := <-sessions; ok {
			ch, reqs, err := session.Accept()
			if err != nil {
				return // the caller has already gone
			}
			if req, ok := <-reqs; ok {
				if err := req.Reply(true, nil); err != nil {
					return // client killed
				}
				select {
				case <-reply:
				case <-t.Context().Done():
					return
				}
				_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0})) // killed callers don't read replies
				_ = ch.Close()                                                                       // the client can close first
				<-t.Context().Done()
				return
			}
		}
	})
}

func TestLoginKilledCallers(t *testing.T) {
	for _, signal := range []syscall.Signal{syscall.SIGKILL, syscall.SIGTERM} {
		t.Run(signal.String(), func(t *testing.T) {
			advance := loginClock(t)
			reply := make(chan struct{})
			var connections atomic.Int32
			alias := loginServer(t, reply, &connections)
			for _, stamp := range []int{1000, 1010} {
				child := startLoginChild(t, alias, stamp)
				require.Equal(t, "connected", child.line(t))
				child.kill(t, signal)
				advance(10 * time.Second)
			}
			c, _, err := ProbeAndConnect(alias, time.Second)
			if c != nil {
				defer c.Close()
			}
			require.ErrorIs(t, err, sshutil.ErrNoAnswer, "killed logins must survive process death")
			assert.EqualValues(t, 2, connections.Load(), "no connection during the pause")
			winner := raceLoginChildren(t, alias, 1040)
			assert.EqualValues(t, 3, connections.Load(), "only one connection after the pause")
			close(reply)
			require.Equal(t, "answered", winner.line(t))
			winner.kill(t, signal)
			for _, stamp := range []int{1041, 1051, 1061} {
				child := startLoginChild(t, alias, stamp)
				require.Equal(t, "connected", child.line(t), "the answer cleared the pause")
				require.Equal(t, "answered", child.line(t))
				child.kill(t, signal)
			}
		})
	}
}

func raceLoginChildren(t *testing.T, alias string, stamp int) *loginChild {
	t.Helper()
	children := make([]*loginChild, 10)
	for i := range children {
		children[i] = startLoginChild(t, alias, stamp)
	}
	var winners []*loginChild
	for _, c := range children {
		if line := c.line(t); line == "connected" {
			winners = append(winners, c)
		} else {
			require.Equal(t, "refused", line)
		}
	}
	require.Len(t, winners, 1, "only one rr may retry a host after 30s")
	return winners[0]
}
