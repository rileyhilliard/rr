package sshutil

import (
	stderrors "errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/rileyhilliard/rr/internal/errors"
)

// knownHostsEntry is the line ssh records for a host it knows as name. Unlike
// knownhosts.Line it keeps name as written: ssh doesn't rewrite an alias.
func knownHostsEntry(name string, key ssh.PublicKey) string {
	return name + " " + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
}

// writeKnownHosts replaces ~/.ssh/known_hosts with one entry per name and key.
func writeKnownHosts(t *testing.T, entries map[string]ssh.PublicKey) string {
	t.Helper()
	var content strings.Builder
	for name, key := range entries {
		content.WriteString(knownHostsEntry(name, key) + "\n")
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

func TestDial_ConcurrentAcceptNewRecordsAnAliasOnce(t *testing.T) {
	_, key := hostKeyTarget(t, "  StrictHostKeyChecking accept-new\n  HostKeyAlias devbox\n")

	const dials = 8
	errs := make([]error, dials)
	var wg sync.WaitGroup
	for i := range dials {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = Dial("target", 5*time.Second)
		}()
	}
	wg.Wait()

	for _, err := range errs {
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unable to authenticate")
	}
	assert.Equal(t, []string{knownHostsEntry("devbox", key)},
		knownHostsLines(t, filepath.Join(os.Getenv("HOME"), ".ssh", "known_hosts")))
}

func TestDial_AcceptNewWithAliasAndDevNullRecordsNothing(t *testing.T) {
	hostKeyTarget(t, "  StrictHostKeyChecking accept-new\n  HostKeyAlias devbox\n  UserKnownHostsFile /dev/null\n")
	warnings := captureWarnings(t)

	_, err := Dial("target", 5*time.Second)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "unable to authenticate", "accepted for this connection")
	assert.Empty(t, warnings())
	assert.NoFileExists(t, filepath.Join(os.Getenv("HOME"), ".ssh", "known_hosts"))
}

// aliasForms are the ways to write a HostKeyAlias that known_hosts could read
// as something other than a plain name.
var aliasForms = []string{"devbox", "localhost:2222", "[devbox]:2200", "[devbox]:22", "fe80::1", "::1"}

func TestDial_AcceptNewRecordsUnderTheHostKeyAlias(t *testing.T) {
	for _, alias := range aliasForms {
		t.Run(alias, func(t *testing.T) {
			settings := "  StrictHostKeyChecking accept-new\n  HostKeyAlias " + alias + "\n"
			_, key := hostKeyTarget(t, settings)
			knownHosts := filepath.Join(os.Getenv("HOME"), ".ssh", "known_hosts")
			want := []string{knownHostsEntry(alias, key)}

			_, err := Dial("target", 5*time.Second)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "unable to authenticate", "new key accepted")
			assert.Equal(t, want, knownHostsLines(t, knownHosts))

			_, err = Dial("target", 5*time.Second)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "unable to authenticate", "recorded key verified")
			assert.Equal(t, want, knownHostsLines(t, knownHosts), "recorded once")

			moveTargetToANewServer(t, settings)
			_, err = Dial("target", 5*time.Second)
			require.Error(t, err)
			var mismatch *HostKeyMismatchError
			assert.True(t, stderrors.As(err, &mismatch), "changed key refused: %v", err)
			assert.Equal(t, want, knownHostsLines(t, knownHosts), "changed key not recorded")
		})
	}
}

// moveTargetToANewServer points "Host target" at another server, which has its
// own host key, leaving known_hosts alone.
func moveTargetToANewServer(t *testing.T, extra string) {
	t.Helper()
	port, _ := startRejectingSSHServer(t, false)
	config := fmt.Sprintf("Host target\n  HostName 127.0.0.1\n  Port %d\n%s", port, extra)
	require.NoError(t, os.WriteFile(filepath.Join(os.Getenv("HOME"), ".ssh", "config"), []byte(config), 0o600))
}

// rr and the system ssh share known_hosts, so each has to find what the other
// recorded, and refuse a different key for the same alias. HashKnownHosts is
// on by default on Debian and Ubuntu.
func TestDial_HostKeyAliasSharesKnownHostsWithSSH(t *testing.T) {
	sshPath, err := exec.LookPath("ssh")
	if err != nil {
		t.Skip("requires ssh")
	}
	for _, alias := range aliasForms {
		settings := "  HostKeyAlias " + alias + "\n"

		t.Run("ssh finds what rr recorded for "+alias, func(t *testing.T) {
			hostKeyTarget(t, "  StrictHostKeyChecking accept-new\n"+settings)
			_, err := Dial("target", 5*time.Second)
			require.Error(t, err)
			require.Contains(t, err.Error(), "unable to authenticate")

			assert.Contains(t, systemSSH(t, sshPath, "StrictHostKeyChecking=yes"), "Permission denied", "host key verified")
		})

		for _, hash := range []string{"no", "yes"} {
			t.Run("rr finds what ssh recorded for "+alias+" with HashKnownHosts "+hash, func(t *testing.T) {
				hostKeyTarget(t, settings)
				require.Contains(t, systemSSH(t, sshPath, "StrictHostKeyChecking=accept-new", "HashKnownHosts="+hash), "Permission denied")

				_, err := Dial("target", 5*time.Second)
				require.Error(t, err)
				assert.Contains(t, err.Error(), "unable to authenticate", "host key verified")

				moveTargetToANewServer(t, "  StrictHostKeyChecking accept-new\n"+settings)
				_, err = Dial("target", 5*time.Second)
				require.Error(t, err)
				var mismatch *HostKeyMismatchError
				assert.True(t, stderrors.As(err, &mismatch), "changed key refused: %v", err)
			})
		}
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

// A host with a hashed ed25519 entry is asked for that key type, not for the
// ecdsa key the server would rather send.
func TestDial_HostKeyAliasFindsAHashedKeysType(t *testing.T) {
	withSSHConfig(t, "")
	withTestKey(t)
	port, keys := startMultiKeySSHServer(t)
	require.NoError(t, os.WriteFile(filepath.Join(os.Getenv("HOME"), ".ssh", "config"),
		[]byte(fmt.Sprintf("Host target\n  HostName 127.0.0.1\n  Port %d\n  HostKeyAlias localhost:2222\n", port)), 0o600))
	writeKnownHosts(t, map[string]ssh.PublicKey{knownhosts.HashHostname("localhost:2222"): keys["ed25519"]})

	_, err := Dial("target", 5*time.Second)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "unable to authenticate", "host key verified")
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
		{name: "alias in known_hosts' [host]:port form", alias: "[devbox]:2200", storedAs: "[devbox]:2200",
			wantError: "host key mismatch for %s (HostKeyAlias [devbox]:2200): server sent ssh-ed25519 key"},
		{name: "alias with a port and no brackets", alias: "localhost:2222", storedAs: "localhost:2222",
			wantError: "host key mismatch for %s (HostKeyAlias localhost:2222): server sent ssh-ed25519 key"},
		{name: "IPv6 alias", alias: "fe80::1", storedAs: "fe80::1",
			wantError: "host key mismatch for %s (HostKeyAlias fe80::1): server sent ssh-ed25519 key"},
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

			assert.Equal(t, []string{knownHostsEntry(storedAs, key)}, knownHostsEntries(t, file))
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
