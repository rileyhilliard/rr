package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/setup"
	"github.com/rileyhilliard/rr/pkg/sshutil"
)

// withKeyPair sets up a HOME with an SSH key.
func withKeyPair(t *testing.T) (publicKey string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	return addKeyPair(t)
}

// addKeyPair puts an SSH key in the test's HOME.
func addKeyPair(t *testing.T) (publicKey string) {
	t.Helper()
	home := os.Getenv("HOME")
	require.NoError(t, os.MkdirAll(filepath.Join(home, ".ssh"), 0o700))
	for _, name := range []string{"id_ed25519", "id_ed25519.pub"} {
		require.NoError(t, os.WriteFile(filepath.Join(home, ".ssh", name), []byte("test key"), 0o600))
	}
	return filepath.Join(home, ".ssh", "id_ed25519.pub")
}

// Without a terminal, a failed setup says what to do. A host that refuses the
// key needs the key copied. For anything else that's the dial's own advice:
// when authentication only ran out of time the host may accept the key
// already, and a host that's new to this machine needs its key accepted.
func TestSetup_ConnectionFailures(t *testing.T) {
	tests := []struct {
		name       string
		reason     host.ProbeFailReason
		cause      error
		wantCode   string
		via        string
		wantAdvice string // empty: the ssh-copy-id command
	}{
		{"key refused", host.ProbeFailAuth, fmt.Errorf("ssh: unable to authenticate"), ErrCodeSSHAuthFailed, "", ""},
		{"jump host refused the key", host.ProbeFailAuth, fmt.Errorf("permission denied (publickey)"), ErrCodeSSHAuthFailed, "jump host 'bastion'", "the dial's advice"},
		{"authentication unfinished", host.ProbeFailAuth, fmt.Errorf("%w: box answered", sshutil.ErrAuthUnfinished), ErrCodeSSHAuthFailed, "", "the dial's advice"},
		{"new host", host.ProbeFailHostKey, fmt.Errorf("knownhosts: key is unknown"), ErrCodeSSHHostKey, "", "the dial's advice"},
		{"unreachable", host.ProbeFailUnreachable, fmt.Errorf("no route to host"), ErrCodeSSHConnectionFail, "", "the dial's advice"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			publicKey := withKeyPair(t)

			var err error
			runCaptured(t, func() {
				err = Setup(SetupOptions{
					Host:           "me@box:2222",
					NonInteractive: true,
					Probe: func(alias string, _ time.Duration) (time.Duration, error) {
						return 0, &host.ProbeError{SSHAlias: alias, Reason: tt.reason, Via: tt.via,
							Cause: errors.WrapWithCode(tt.cause, errors.ErrSSH, "Dial failed", "the dial's advice")}
					},
				})
			})

			result := ErrorToJSON(err)
			require.NotNil(t, result)
			assert.Equal(t, tt.wantCode, result.Code)
			assert.Contains(t, result.Cause, tt.cause.Error())
			if tt.wantAdvice == "" {
				assert.Contains(t, result.Suggestion, "ssh-copy-id -i '"+publicKey+"' -p 2222 me@box")
			} else {
				assert.Equal(t, tt.wantAdvice, result.Suggestion)
			}
		})
	}
}

// A configured host's name isn't something ssh knows, so setup uses its first
// address. Anything else is an SSH target already.
func TestSetup_Target(t *testing.T) {
	for name, want := range map[string]string{"mini": "me@mini-lan", "me@new-machine": "me@new-machine"} {
		writeGlobalConfig(t, "version: 1\nhosts:\n  mini:\n    ssh: [me@mini-lan, me@mini-vpn]\n    dir: ~/x\n")
		addKeyPair(t)

		var probed []string
		runCaptured(t, func() {
			_ = Setup(SetupOptions{Host: name, NonInteractive: true, Probe: func(alias string, _ time.Duration) (time.Duration, error) {
				probed = append(probed, alias)
				return 0, fmt.Errorf("no route to host")
			}})
		})
		assert.Equal(t, []string{want}, probed, name)
	}
}

// A copy that fails, or that doesn't get the key accepted, fails the command.
// A login works when ssh says so, whatever it prints on the way.
func TestCopyKeyAndTest(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires sh")
	}
	tests := []struct {
		name     string
		copyID   string
		ssh      string
		wantErr  string
		wantCode string
	}{
		{"works", "exit 0", "echo 'WARNING: connection is not using a post-quantum key exchange' >&2", "", ""},
		{"copy refused", "echo 'Permission denied' >&2; exit 1", "exit 0", "Permission denied on me@box:2222", ErrCodeSSHConnectionFail},
		{"key still refused", "exit 0", "echo 'Permission denied (publickey)' >&2; exit 255", "Copied the key, but me@box:2222 still doesn't accept it", ErrCodeSSHAuthFailed},
		{"connection lost", "exit 0", "echo 'Connection reset' >&2; exit 255", "SSH connection to me@box:2222 failed", ErrCodeSSHConnectionFail},
	}
	// ssh and ssh-copy-id don't read a port in the host.
	const needsPort = `case "$*" in *"-p 2222 me@box"*) ;; *) echo "bad arguments: $*" >&2; exit 9;; esac`
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			publicKey := withKeyPair(t)
			bin := t.TempDir()
			for name, script := range map[string]string{"ssh-copy-id": tt.copyID, "ssh": tt.ssh} {
				require.NoError(t, os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+needsPort+"\n"+script+"\n"), 0o755)) // #nosec G306 -- stand-in must be executable
			}
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

			var err error
			runCaptured(t, func() {
				err = copyKeyAndTest("me@box:2222", &setup.KeyInfo{Path: strings.TrimSuffix(publicKey, ".pub"), PublicPath: publicKey})
			})

			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			result := ErrorToJSON(err)
			require.NotNil(t, result)
			assert.Equal(t, tt.wantErr, result.Message)
			assert.Equal(t, tt.wantCode, result.Code)
		})
	}
}

// go test has no terminal, so the command fails instead of prompting.
func TestSetupCommand_WithoutTerminal(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	var err error
	runCaptured(t, func() { err = setupCommand("box") })

	result := ErrorToJSON(err)
	require.NotNil(t, result)
	assert.Equal(t, "No SSH keys on this machine", result.Message)
}

// Adding a host tests the connection too, and shows the same advice as rr
// setup, with the flag that skips the test.
func TestConnectionTest_KeepsTheDialsAdvice(t *testing.T) {
	tests := map[string]func() error{
		"rr init": func() error { _, err := testConnectionNonInteractive("me@box:2222"); return err },
		"rr host add": func() error {
			hostAddName, hostAddSSH = "mini", "me@box:2222"
			t.Cleanup(func() { hostAddName, hostAddSSH = "", "" })
			return hostAddNonInteractive(&config.GlobalConfig{Hosts: map[string]config.Host{}}, false)
		},
	}
	for name, run := range tests {
		t.Run(name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir()) // no key, so the dial stops before the network
			t.Setenv("SSH_AUTH_SOCK", "")
			t.Setenv("RR_TEST_SSH_KEY", "")

			var err error
			runCaptured(t, func() { err = run() })

			result := ErrorToJSON(err)
			require.NotNil(t, result)
			assert.Equal(t, "No SSH auth methods available", result.Message)
			assert.Equal(t, "Check your keys are loaded: ssh-add -l"+skipProbeHint, result.Suggestion)
		})
	}
}
