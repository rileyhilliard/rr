package sshutil

import (
	"crypto/ed25519"
	"crypto/rand"
	stderrors "errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"

	"github.com/rileyhilliard/rr/internal/errors"
)

// route is how a test's Dial gets to its server on localhost.
type route struct {
	name  string
	proxy bool // through a ProxyJump whose stand-in ssh relays with nc
}

var routes = []route{{"direct", false}, {"through a jump host", true}}

// configure points the alias "target" at port over the route.
func (r route) configure(t *testing.T, port int) {
	t.Helper()
	config := fmt.Sprintf("Host target\n  HostName 127.0.0.1\n  Port %d\n  StrictHostKeyChecking no\n", port)
	if r.proxy {
		if _, err := exec.LookPath("nc"); err != nil {
			t.Skip("requires nc")
		}
		config += "  ProxyJump bastion\n"
	}
	withSSHConfig(t, config)
	withTestKey(t)
	if r.proxy {
		withFakeSSH(t, fmt.Sprintf("exec nc 127.0.0.1 %d", port))
	}
}

// startTCPServer hands each connection to a localhost port to serve, and
// returns the port. Connections are closed when the test ends.
func startTCPServer(t *testing.T, serve func(net.Conn)) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	ended := make(chan struct{})
	t.Cleanup(func() {
		close(ended)
		ln.Close()
	})
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go serve(c)
			go func() {
				<-ended
				c.Close()
			}()
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port
}

// startSSHServer runs an SSH server that accepts any key once authenticate
// returns, and answers global requests.
func startSSHServer(t *testing.T, authenticate func()) int {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	signer, err := ssh.NewSignerFromKey(priv)
	require.NoError(t, err)
	config := &ssh.ServerConfig{
		// The smallest threshold there is, so a few requests renegotiate keys
		// and the client checks the host key again.
		Config: ssh.Config{RekeyThreshold: 1},
		PublicKeyCallback: func(ssh.ConnMetadata, ssh.PublicKey) (*ssh.Permissions, error) {
			authenticate()
			return nil, nil
		},
	}
	config.AddHostKey(signer)
	return startTCPServer(t, func(c net.Conn) {
		_, chans, reqs, err := ssh.NewServerConn(c, config)
		if err != nil {
			return
		}
		go func() {
			for range chans {
			}
		}()
		for req := range reqs {
			_ = req.Reply(true, nil)
		}
	})
}

// setAuthTimeout shortens the authentication limit for one test.
func setAuthTimeout(t *testing.T, limit time.Duration) {
	t.Helper()
	original := authTimeout
	authTimeout = limit
	t.Cleanup(func() { authTimeout = original })
}

// dialTarget dials "target", failing the test if Dial never returns.
func dialTarget(t *testing.T, timeout time.Duration) (client *Client, err error) {
	t.Helper()
	withTimeout(t, "Dial to return", func() { client, err = Dial("target", timeout) })
	if client != nil {
		t.Cleanup(func() { client.Close() })
	}
	return client, err
}

// Regression: only proxied connections had a limit on the SSH handshake, so
// a machine that accepted TCP and then said nothing held Dial, and every
// host after it, for good.
func TestDial_ServerThatNeverSpeaksSSHTimesOut(t *testing.T) {
	tests := []struct {
		name  string
		serve func(net.Conn)
	}{
		{"says nothing", func(net.Conn) {}},
		{"sends its version, then nothing", func(c net.Conn) {
			_, _ = io.WriteString(c, "SSH-2.0-frozen\r\n")
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			port := startTCPServer(t, tt.serve)
			routes[0].configure(t, port)

			_, err := dialTarget(t, 300*time.Millisecond)

			require.Error(t, err)
			assert.True(t, errors.IsCode(err, errors.ErrSSH), "got %v", err)
			assert.ErrorIs(t, err, os.ErrDeadlineExceeded)
			address := fmt.Sprintf("127.0.0.1:%d", port)
			assert.Contains(t, err.Error(), "Timed out waiting for 'target' at "+address)
			assert.Contains(t, err.Error(), "no SSH response from "+address+" within 300ms")
			assert.Contains(t, err.Error(), "probe_timeout")
		})
	}
}

// Authentication can wait on a person approving a key, so it isn't held to
// the caller's timeout.
func TestDial_SlowAuthenticationOutlastsTheDialTimeout(t *testing.T) {
	const dialTimeout = time.Second
	for _, r := range routes {
		t.Run(r.name, func(t *testing.T) {
			r.configure(t, startSSHServer(t, func() {
				time.Sleep(dialTimeout + 500*time.Millisecond)
			}))

			client, err := dialTarget(t, dialTimeout)

			require.NoError(t, err)
			_, _, err = client.SendRequest("ping", true, nil)
			assert.NoError(t, err, "the connection works")
		})
	}
}

// The error is about authentication, not a timeout, which callers report as
// the host being offline, nor a jump host that did its job.
func TestDial_AuthenticationThatNeverFinishesSaysSo(t *testing.T) {
	for _, r := range routes {
		t.Run(r.name, func(t *testing.T) {
			setAuthTimeout(t, 300*time.Millisecond)
			ended := make(chan struct{})
			t.Cleanup(func() { close(ended) })
			r.configure(t, startSSHServer(t, func() { <-ended }))

			_, err := dialTarget(t, 5*time.Second)

			assertAuthUnfinished(t, err)
		})
	}
}

// An agent waiting for approval blocks rr on the agent's socket, where
// closing the SSH connection doesn't wake it. The limit has to hold anyway.
func TestDial_AgentPromptNobodyAnswersTimesOut(t *testing.T) {
	setAuthTimeout(t, 300*time.Millisecond)
	routes[0].configure(t, startSSHServer(t, func() {}))
	t.Setenv("RR_TEST_SSH_KEY", "")
	socket := startUnansweredAgent(t)
	config := filepath.Join(os.Getenv("HOME"), ".ssh", "config")
	content, err := os.ReadFile(config)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(config, append(content, []byte("  IdentityAgent "+socket+"\n")...), 0o600))

	_, err = dialTarget(t, 5*time.Second)

	assertAuthUnfinished(t, err)
}

func assertAuthUnfinished(t *testing.T, err error) {
	t.Helper()
	require.Error(t, err)
	assert.True(t, errors.IsCode(err, errors.ErrSSH), "got %v", err)
	var pe *ProxyError
	assert.False(t, stderrors.As(err, &pe), "the jump host isn't at fault: %v", err)
	msg := err.Error()
	assert.Contains(t, msg, "Authentication with 'target' didn't finish")
	// The phrase internal/host/probe.go classifies authentication failures by.
	assert.Contains(t, msg, "authentication failed")
	assert.Contains(t, msg, "300ms")
	assert.Contains(t, msg, "approval prompt")
	// The words it classifies unreachable hosts by.
	assert.NotContains(t, strings.ToLower(msg), "timeout")
	assert.NotContains(t, strings.ToLower(msg), "timed out")
}

// Neither limit outlives the handshake. That includes a later key exchange,
// when the client checks the host key again: it must not start the
// authentication limit on a connection in use.
func TestDial_LimitsEndWithTheHandshake(t *testing.T) {
	const limit = time.Second
	setAuthTimeout(t, limit)
	routes[0].configure(t, startSSHServer(t, func() {}))
	client, err := dialTarget(t, limit)
	require.NoError(t, err)

	for end := time.Now().Add(limit + 500*time.Millisecond); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		_, _, err := client.SendRequest("ping", true, nil)
		require.NoError(t, err, "the connection stays up")
	}
}

// Zero means no limit, as it does for net.DialTimeout.
func TestDial_ZeroTimeoutIsNoLimit(t *testing.T) {
	for _, r := range routes {
		t.Run(r.name, func(t *testing.T) {
			r.configure(t, startSSHServer(t, func() {}))

			_, err := dialTarget(t, 0)

			require.NoError(t, err)
		})
	}
}

// When a limit runs out just as its phase ends, the phase ended: rr neither
// closes a connection that got through nor blames the wrong phase. A select
// with both ready picks at random, hence the repeats.
func TestEndedBefore_PrefersAPhaseThatEndedAtTheLimit(t *testing.T) {
	const repeats = 100
	ended := make(chan struct{})
	close(ended)
	for range repeats {
		limit := make(chan time.Time, 1)
		limit <- time.Now()
		require.True(t, endedBefore(ended, limit))
	}
	limit := make(chan time.Time, 1)
	limit <- time.Now()
	assert.False(t, endedBefore(make(chan struct{}), limit), "a phase still running is out of time")
}

// startUnansweredAgent runs an ssh-agent that lists a key but never signs
// with it, like one showing a prompt nobody sees, and returns its socket.
func startUnansweredAgent(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "rr-agent") // short: unix socket paths are limited
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	socket := filepath.Join(dir, "agent.sock")
	ln, err := net.Listen("unix", socket)
	require.NoError(t, err)
	t.Cleanup(func() { ln.Close() })

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	keyring := agent.NewKeyring()
	require.NoError(t, keyring.Add(agent.AddedKey{PrivateKey: priv}))
	ended := make(chan struct{})
	t.Cleanup(CloseAgent)
	t.Cleanup(func() { close(ended) })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { _ = agent.ServeAgent(&unansweredAgent{Agent: keyring, ended: ended}, c) }()
		}
	}()
	return socket
}

// unansweredAgent is an agent whose signatures wait until the test ends.
type unansweredAgent struct {
	agent.Agent
	ended <-chan struct{}
}

func (a *unansweredAgent) Sign(ssh.PublicKey, []byte) (*ssh.Signature, error) {
	<-a.ended
	return nil, stderrors.New("the test ended")
}
