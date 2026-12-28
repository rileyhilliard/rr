package sshutil

import (
	"crypto/ed25519"
	"crypto/rand"
	stderrors "errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/rileyhilliard/rr/internal/errors"
)

// writeKnownHosts replaces ~/.ssh/known_hosts with one entry per name and key.
func writeKnownHosts(t *testing.T, entries map[string]ssh.PublicKey) string {
	t.Helper()
	var content strings.Builder
	for name, key := range entries {
		content.WriteString(knownhosts.Line([]string{name}, key) + "\n")
	}
	path := filepath.Join(os.Getenv("HOME"), ".ssh", "known_hosts")
	require.NoError(t, os.WriteFile(path, []byte(content.String()), 0o600))
	return path
}

// The key is stored under the alias alone, though the server isn't on port
// 22. ssh lowercases the alias, so known_hosts has it in lower case. The
// server also has an ecdsa key, which it would send if rr didn't ask for the
// type stored under the alias.
func TestDial_HostKeyAliasFindsTheStoredKey(t *testing.T) {
	withSSHConfig(t, "")
	withTestKey(t)
	port, keys := startMultiKeySSHServer(t)
	require.NoError(t, os.WriteFile(filepath.Join(os.Getenv("HOME"), ".ssh", "config"),
		[]byte(fmt.Sprintf("Host target\n  HostName 127.0.0.1\n  Port %d\n  HostKeyAlias DevBox\n", port)), 0o600))
	writeKnownHosts(t, map[string]ssh.PublicKey{"devbox": keys["ed25519"]})

	_, err := Dial("target", 5*time.Second)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "unable to authenticate", "host key verified")
}

// With an alias set, what known_hosts has for the address doesn't count.
func TestDial_HostKeyAliasReplacesTheAddress(t *testing.T) {
	addr, key := hostKeyTarget(t, "  HostKeyAlias devbox\n")
	writeKnownHosts(t, map[string]ssh.PublicKey{knownhosts.Normalize(addr): key})

	_, err := Dial("target", 5*time.Second)

	require.Error(t, err)
	var rrErr *errors.Error
	require.True(t, stderrors.As(err, &rrErr))
	assert.Contains(t, rrErr.Suggestion, "Host key not trusted")
	assert.Contains(t, rrErr.Suggestion, "found no key for 'devbox' (its HostKeyAlias)")
}

// An alias rr can't look up as ssh does is ignored with a warning. Either way
// accept-new records the key once, where the next dial finds it, so a changed
// key is refused.
func TestDial_AcceptNewWithAHostKeyAlias(t *testing.T) {
	tests := []struct {
		alias   string
		ignored bool // recorded under the address instead
	}{
		{alias: "devbox"},
		{alias: "localhost:2222", ignored: true},
		{alias: "[box]:2200", ignored: true},
		{alias: "fe80::1", ignored: true},
	}
	for _, tt := range tests {
		t.Run(tt.alias, func(t *testing.T) {
			withSSHConfig(t, "")
			withTestKey(t)
			port, key, changeKey := startKeyChangingSSHServer(t)
			require.NoError(t, os.WriteFile(filepath.Join(os.Getenv("HOME"), ".ssh", "config"),
				[]byte(fmt.Sprintf("Host target\n  HostName 127.0.0.1\n  Port %d\n  StrictHostKeyChecking accept-new\n  HostKeyAlias %s\n", port, tt.alias)), 0o600))
			knownHosts := filepath.Join(os.Getenv("HOME"), ".ssh", "known_hosts")
			warnings := captureWarnings(t)
			name := tt.alias
			if tt.ignored {
				name = fmt.Sprintf("[127.0.0.1]:%d", port)
			}
			want := []string{knownhosts.Line([]string{name}, key)}

			_, err := Dial("target", 5*time.Second)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "unable to authenticate", "new key accepted")
			assert.Equal(t, want, knownHostsLines(t, knownHosts))

			_, err = Dial("target", 5*time.Second)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "unable to authenticate", "recorded key verified")

			changeKey()
			_, err = Dial("target", 5*time.Second)
			require.Error(t, err)
			var mismatch *HostKeyMismatchError
			assert.True(t, stderrors.As(err, &mismatch), "changed key refused: %v", err)
			assert.Equal(t, want, knownHostsLines(t, knownHosts), "recorded once, changed key not recorded")

			if !tt.ignored {
				assert.Empty(t, warnings())
				return
			}
			require.Len(t, warnings(), 1, "warned once over three dials")
			assert.Contains(t, warnings()[0], "HostKeyAlias "+tt.alias+" for 'target'")
			assert.Contains(t, warnings()[0], "rr checks the host's key under its address instead")
			assert.Contains(t, warnings()[0], "Use an alias without a port or brackets")
		})
	}
}

// ssh records the key under the alias, where rr doesn't look, so accepting the
// key with ssh helps only once the alias is changed.
func TestDial_UnknownKeyWithAnIgnoredAliasSaysToChangeTheAlias(t *testing.T) {
	hostKeyTarget(t, "  HostKeyAlias localhost:2222\n")
	captureWarnings(t)

	_, err := Dial("target", 5*time.Second)

	var rrErr *errors.Error
	require.ErrorAs(t, err, &rrErr)
	assert.Contains(t, rrErr.Suggestion, "Change HostKeyAlias for 'target' in ~/.ssh/config to a name without a port or brackets, then accept the key once")
}

// The warning says rr checks the key under the address, so it has no place
// where rr checks no key.
func TestDial_IgnoredAliasIsSilentWithoutHostKeyChecks(t *testing.T) {
	hostKeyTarget(t, "  HostKeyAlias localhost:2222\n  StrictHostKeyChecking no\n")
	warnings := captureWarnings(t)

	_, err := Dial("target", 5*time.Second)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "unable to authenticate", "connected without a key check")
	assert.Empty(t, warnings())
}

// startKeyChangingSSHServer runs an SSH server on localhost that accepts no
// credentials. changeKey gives it a new host key on the same port.
func startKeyChangingSSHServer(t *testing.T) (port int, key ssh.PublicKey, changeKey func()) {
	t.Helper()
	var current atomic.Pointer[ssh.ServerConfig]
	useNewKey := func() ssh.PublicKey {
		_, priv, err := ed25519.GenerateKey(rand.Reader)
		require.NoError(t, err)
		signer, err := ssh.NewSignerFromKey(priv)
		require.NoError(t, err)
		config := &ssh.ServerConfig{
			PublicKeyCallback: func(ssh.ConnMetadata, ssh.PublicKey) (*ssh.Permissions, error) {
				return nil, fmt.Errorf("denied")
			},
		}
		config.AddHostKey(signer)
		current.Store(config)
		return signer.PublicKey()
	}
	key = useNewKey()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				_, _, _, _ = ssh.NewServerConn(c, current.Load())
			}()
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port, key, func() { useNewKey() }
}

// rr and the system ssh share known_hosts, so each has to find what the other
// recorded under an alias. HashKnownHosts is on by default on Debian and
// Ubuntu.
func TestDial_HostKeyAliasSharesKnownHostsWithSSH(t *testing.T) {
	sshPath, err := exec.LookPath("ssh")
	if err != nil {
		t.Skip("requires ssh")
	}
	const alias = "  HostKeyAlias DevBox\n"

	t.Run("ssh finds what rr recorded", func(t *testing.T) {
		hostKeyTarget(t, "  StrictHostKeyChecking accept-new\n"+alias)
		_, err := Dial("target", 5*time.Second)
		require.Error(t, err)
		require.Contains(t, err.Error(), "unable to authenticate")

		assert.Contains(t, systemSSH(t, sshPath, "StrictHostKeyChecking=yes"), "Permission denied", "host key verified")
	})

	for _, hash := range []string{"no", "yes"} {
		t.Run("rr finds what ssh recorded with HashKnownHosts "+hash, func(t *testing.T) {
			hostKeyTarget(t, alias)
			require.Contains(t, systemSSH(t, sshPath, "StrictHostKeyChecking=accept-new", "HashKnownHosts="+hash), "Permission denied")

			_, err := Dial("target", 5*time.Second)

			require.Error(t, err)
			assert.Contains(t, err.Error(), "unable to authenticate", "host key verified")
		})
	}
}

// systemSSH runs the real ssh for "target" with the test's config, and returns
// what it printed. The test server denies every login, so "Permission denied"
// means the host key passed. ssh finds ~ through the user database, not HOME,
// so the files are named outright.
func systemSSH(t *testing.T, sshPath string, options ...string) string {
	t.Helper()
	dir := filepath.Join(os.Getenv("HOME"), ".ssh")
	args := []string{"-F", filepath.Join(dir, "config")}
	for _, option := range append(options, "BatchMode=yes", "ConnectTimeout=5", "IdentityFile="+filepath.Join(dir, "id_ed25519"),
		"IdentitiesOnly=yes", "UserKnownHostsFile="+filepath.Join(dir, "known_hosts"), "GlobalKnownHostsFile=/dev/null") {
		args = append(args, "-o", option)
	}
	out, err := exec.CommandContext(t.Context(), sshPath, append(args, "target", "exit")...).CombinedOutput()
	require.Error(t, err, "the server denies every login")
	return string(out)
}

// Runs the commands a mismatch error prints, as a user pasting them would,
// and checks that rr then trusts the host.
func TestDial_MismatchCommandsFixTheHost(t *testing.T) {
	for _, tool := range []string{"ssh-keygen", "ssh-keyscan", "awk"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("requires %s", tool)
		}
	}
	tests := []struct {
		name      string
		alias     string // HostKeyAlias; "" for none
		storedAs  string // its known_hosts name; "" for the address
		wantError string // %s is the address dialed
	}{
		{name: "no alias", wantError: "host key mismatch for %s: server sent ssh-ed25519 key"},
		{name: "alias", alias: "devbox", storedAs: "devbox",
			wantError: "host key mismatch for %s (HostKeyAlias devbox): server sent ssh-ed25519 key"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			extra := ""
			if tt.alias != "" {
				extra = "  HostKeyAlias " + tt.alias + "\n"
			}
			addr, key := hostKeyTarget(t, extra)
			storedAs := tt.storedAs
			if storedAs == "" {
				storedAs = knownhosts.Normalize(addr)
			}
			file := writeKnownHosts(t, map[string]ssh.PublicKey{storedAs: otherHostKey(t)})

			_, err := Dial("target", 5*time.Second)

			require.Error(t, err)
			var mismatch *HostKeyMismatchError
			require.True(t, stderrors.As(err, &mismatch), "want a mismatch: %v", err)
			assert.Equal(t, fmt.Sprintf(tt.wantError, addr), mismatch.Error())

			runPrintedCommands(t, mismatch.Suggestion())

			assert.Equal(t, []string{knownhosts.Line([]string{storedAs}, key)}, knownHostsEntries(t, file))
			_, err = Dial("target", 5*time.Second)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "unable to authenticate", "host key verified")
		})
	}
}

// knownHostsEntries is the file's lines without comments: some versions of
// ssh-keyscan print the server's banner as one.
func knownHostsEntries(t *testing.T, path string) []string {
	t.Helper()
	return slices.DeleteFunc(knownHostsLines(t, path), func(line string) bool {
		return strings.HasPrefix(line, "#")
	})
}

// runPrintedCommands runs each ssh-keygen and ssh-keyscan line of suggestion.
func runPrintedCommands(t *testing.T, suggestion string) {
	t.Helper()
	ran := 0
	for _, line := range strings.Split(suggestion, "\n") {
		command := strings.TrimSpace(line)
		if !strings.HasPrefix(command, "ssh-key") {
			continue
		}
		out, err := exec.CommandContext(t.Context(), "sh", "-c", command).CombinedOutput()
		require.NoError(t, err, "%s: %s", command, out)
		ran++
	}
	require.Equal(t, 2, ran, "one ssh-keygen and one ssh-keyscan in:\n%s", suggestion)
}

// ssh-keyscan doesn't read ~/.ssh/config, so it gets the address and port,
// while ssh-keygen -R gets the alias.
func TestHostKeyMismatchError_SuggestionWithAlias(t *testing.T) {
	e := &HostKeyMismatchError{
		Hostname:     "10.0.0.5:2222",
		HostKeyAlias: "devbox",
		ReceivedType: "ssh-ed25519",
		KnownHosts:   "/home/user/.ssh/known_hosts",
	}

	s := e.Suggestion()

	assert.Contains(t, s, "    ssh-keygen -R 'devbox' -f /home/user/.ssh/known_hosts\n")
	assert.Contains(t, s, "    ssh-keyscan -p 2222 -t rsa,ecdsa,ed25519 10.0.0.5 | "+
		"awk -v name='devbox' '/^[^#]/ {print name, $2, $3}' >> /home/user/.ssh/known_hosts")
}
