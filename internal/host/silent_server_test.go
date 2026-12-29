package host

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	"github.com/rileyhilliard/rr/internal/config"
	rrerrors "github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/pkg/sshutil"
)

const silentDialTimeout = time.Second

// listen serves connections on localhost until the test ends, and returns
// the address.
func listen(t *testing.T, serve func(net.Conn)) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	var wg sync.WaitGroup
	ended := make(chan struct{})
	t.Cleanup(func() {
		close(ended)
		ln.Close()
		wg.Wait()
	})
	wg.Go(func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Go(func() { serve(c) })
			wg.Go(func() {
				<-ended
				c.Close()
			})
		}
	})
	return ln.Addr().String()
}

// silentServer accepts connections and never writes to them, like a frozen
// machine whose kernel still answers.
func silentServer(t *testing.T) string {
	t.Helper()
	return listen(t, func(net.Conn) {})
}

// aliasServer counts accepted sockets and authentication attempts separately.
// A test can delay the host key or hold a login until another alias answers.
type aliasServer struct {
	addr        string
	connections atomic.Int32
	logins      atomic.Int32
	closed      atomic.Int32
}

func startAliasServer(t *testing.T, beforeKey <-chan struct{}, login func() error) *aliasServer {
	t.Helper()
	server := &aliasServer{}
	signer, err := ssh.NewSignerFromKey(newKey(t))
	require.NoError(t, err)
	cfg := &ssh.ServerConfig{
		PublicKeyCallback: func(ssh.ConnMetadata, ssh.PublicKey) (*ssh.Permissions, error) {
			server.logins.Add(1)
			if login != nil {
				return nil, login()
			}
			return nil, nil
		},
	}
	cfg.AddHostKey(signer)
	server.addr = listen(t, func(c net.Conn) {
		server.connections.Add(1)
		defer server.closed.Add(1)
		defer c.Close()
		if beforeKey != nil {
			select {
			case <-beforeKey:
			case <-t.Context().Done():
				return
			}
		}
		_, _, reqs, err := ssh.NewServerConn(c, cfg)
		if err == nil {
			ssh.DiscardRequests(reqs)
		}
	})
	return server
}

func (s *aliasServer) waitForClose(t *testing.T) {
	t.Helper()
	require.Eventually(t, func() bool { return s.closed.Load() == 1 },
		3*time.Second, 5*time.Millisecond, "connection to %s still open", s.addr)
}

func newKey(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	return priv
}

// withSSHHome points HOME at a temp dir with a key and a config that skips
// host key checks, and hides any agent, so real dials reach the test servers.
func withSSHHome(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SSH_AUTH_SOCK", "")
	t.Setenv("RR_TEST_SSH_KEY", "")
	block, err := ssh.MarshalPrivateKey(newKey(t), "")
	require.NoError(t, err)
	sshDir := filepath.Join(home, ".ssh")
	require.NoError(t, os.MkdirAll(sshDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(sshDir, "id_ed25519"), pem.EncodeToMemory(block), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(sshDir, "config"), []byte("Host *\n  StrictHostKeyChecking no\n"), 0o600))
}

// within fails the test if fn hangs, as a dial to a silent server used to.
func within(t *testing.T, limit time.Duration, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	select {
	case <-done:
	case <-time.After(limit):
		t.Fatalf("still waiting after %s", limit)
	}
}

// Regression: a server that accepted TCP and never spoke SSH held its dial
// for good, and the race waits for every dial, so the host never failed and
// rr never moved on.
func TestDialAliases_SilentServerTimesOut(t *testing.T) {
	withSSHHome(t)
	silent := silentServer(t)

	var err error
	within(t, 10*time.Second, func() {
		_, err = DialAliases("mini", []string{silent}, DialOptions{Timeout: silentDialTimeout})
	})

	var probeErr *ProbeError
	require.ErrorAs(t, err, &probeErr)
	assert.Equal(t, ProbeFailTimeout, probeErr.Reason)
	assert.Contains(t, err.Error(), "said nothing", "the dial's advice is kept")
	assert.NotContains(t, err.Error(), "probe_timeout", "this caller's timeout is fixed")
}

func TestDialAliases_WorkingAliasWinsOverASilentOne(t *testing.T) {
	withSSHHome(t)
	silent, working := silentServer(t), startAliasServer(t, nil, nil).addr

	var win *DialResult
	var err error
	within(t, 10*time.Second, func() {
		win, err = DialAliases("mini", []string{silent, working}, DialOptions{
			Timeout: silentDialTimeout,
			// Long enough that the race ends because the silent alias failed,
			// not because rr stopped waiting for it.
			Grace: time.Minute,
		})
	})

	require.NoError(t, err)
	defer win.Client.Close()
	assert.Equal(t, working, win.Alias)
}

// The selector dials with the user's probe_timeout, so raising it is advice
// that works there.
func TestSelector_SilentServerSuggestsRaisingProbeTimeout(t *testing.T) {
	withSSHHome(t)
	selector := NewSelector(map[string]config.Host{"mini": {SSH: []string{silentServer(t)}}})
	selector.SetTimeout(silentDialTimeout)

	var err error
	within(t, 10*time.Second, func() { _, err = selector.Select("mini") })

	require.Error(t, err)
	assert.Contains(t, err.Error(), "raise probe_timeout under defaults in ~/.rr/config.yaml")
}

// Unfinished authentication is an authentication failure, not an offline host.
func TestCategorizeProbeError_UnfinishedAuthentication(t *testing.T) {
	err := rrerrors.WrapWithCode(
		fmt.Errorf("%w: 10.0.0.5:22 answered, but signing in took longer than 2m0s", sshutil.ErrAuthUnfinished),
		rrerrors.ErrSSH, "Authentication with 'mini' didn't finish", "Look for an approval prompt")

	assert.Equal(t, ProbeFailAuth, categorizeProbeError("mini", err).Reason)
}
