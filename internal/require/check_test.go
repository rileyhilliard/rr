package require

import (
	"bytes"
	"io"
	"os"
	osexec "os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	rrerrors "github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/pkg/sshutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// shellClient runs each command in a local shell, standing in for the SSH
// session so the check's real shell semantics are exercised. Only Exec is
// implemented; the embedded interface covers the rest.
type shellClient struct{ sshutil.SSHClient }

func (shellClient) Exec(cmd string) ([]byte, []byte, int, error) {
	var stdout, stderr bytes.Buffer
	c := osexec.Command("sh", "-c", cmd)
	c.Stdout, c.Stderr = &stdout, &stderr
	err := c.Run()
	if exitErr, ok := err.(*osexec.ExitError); ok {
		return stdout.Bytes(), stderr.Bytes(), exitErr.ExitCode(), nil
	}
	if err != nil {
		return nil, nil, -1, err
	}
	return stdout.Bytes(), stderr.Bytes(), 0, nil
}

// A tool that only the host's setup_commands put on PATH (a bun or node
// install under $HOME) is there for every command rr runs, so the requirement
// check must see it too. The project dir isn't needed: requirements are
// checked before the first sync creates it.
func TestCheckRequirement_UsesHostSetupCommands(t *testing.T) {
	if _, err := osexec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	t.Setenv("HOME", t.TempDir()) // no rc files to source

	binDir := t.TempDir()
	tool := filepath.Join(binDir, "rrprobetool")
	require.NoError(t, os.WriteFile(tool, []byte("#!/bin/sh\n"), 0o755))

	hostCfg := &config.Host{
		Shell:         "bash -c",
		Dir:           filepath.Join(t.TempDir(), "not-synced-yet"),
		SetupCommands: []string{`export PATH="` + binDir + `:$PATH"`},
	}

	got, err := CheckRequirement(t.Context(), &host.Connection{Client: shellClient{}, Host: *hostCfg}, "rrprobetool")
	require.NoError(t, err)
	assert.True(t, got.Satisfied, "setup_commands put the tool on PATH")
	assert.Equal(t, tool, got.Path)

	// Setup commands that print (nvm announcing a version) don't end up in the path.
	hostCfg.SetupCommands = append([]string{"echo Now using node v20"}, hostCfg.SetupCommands...)
	got, err = CheckRequirement(t.Context(), &host.Connection{Client: shellClient{}, Host: *hostCfg}, "rrprobetool")
	require.NoError(t, err)
	assert.True(t, got.Satisfied)
	assert.Equal(t, tool, got.Path)

	got, err = CheckRequirement(t.Context(), &host.Connection{Client: shellClient{}, Host: config.Host{Shell: "bash -c"}}, "rrprobetool")
	require.NoError(t, err, "a missing tool isn't an error")
	assert.False(t, got.Satisfied, "without the setup command the tool isn't on PATH")
}

// A failing setup command stops the lookup before it runs. That's reported as
// the setup failing, not as the tool missing (which would point at
// `rr provision` for a tool that may well be installed).
func TestCheckRequirement_SetupCommandFails(t *testing.T) {
	if _, err := osexec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	t.Setenv("HOME", t.TempDir())

	hostCfg := &config.Host{
		Shell:         "bash -c",
		SetupCommands: []string{"echo 'no such venv' >&2; false"},
	}
	_, err := CheckRequirement(t.Context(), &host.Connection{Client: shellClient{}, Host: *hostCfg}, "sh")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no such venv")

	results, err := CheckAll(t.Context(), &host.Connection{Name: "box", Client: shellClient{}, Host: *hostCfg}, []string{"sh", "bash"}, NewCache())
	require.Error(t, err)
	assert.Nil(t, results)
}

// An alias from an rc file isn't expanded in the non-interactive shell a run
// uses, so it doesn't satisfy a requirement.
func TestCheckRequirement_AliasDoesNotCount(t *testing.T) {
	if _, err := osexec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	rc := "alias rrprobealias=true\n"
	require.NoError(t, os.WriteFile(filepath.Join(home, ".bashrc"), []byte(rc), 0o644))

	got, err := CheckRequirement(t.Context(), &host.Connection{Client: shellClient{}, Host: config.Host{Shell: "bash -c"}}, "rrprobealias")
	require.NoError(t, err)
	assert.False(t, got.Satisfied, "path: %q", got.Path)
}

// A host shell that can't start is a check that couldn't run, not every tool
// missing (which would send rr provision off to install them).
func TestCheckRequirement_HostShellFails(t *testing.T) {
	_, err := CheckRequirement(t.Context(), &host.Connection{Client: shellClient{}, Host: config.Host{Shell: "/nonexistent/shell -c"}}, "sh")
	require.Error(t, err)
}

// A relative PATH entry (./node_modules/.bin) resolves from the project dir,
// as in a run. Before the first sync the dir is missing and the lookup still
// runs.
func TestCheckRequirement_RelativePathFromProjectDir(t *testing.T) {
	if _, err := osexec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	t.Setenv("HOME", t.TempDir())

	projectDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(projectDir, "bin"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(projectDir, "bin", "rrprobetool"), []byte("#!/bin/sh\n"), 0o755))

	hostCfg := &config.Host{
		Shell:         "bash -c",
		Dir:           projectDir,
		SetupCommands: []string{`export PATH="./bin:$PATH"`},
	}
	got, err := CheckRequirement(t.Context(), &host.Connection{Client: shellClient{}, Host: *hostCfg}, "rrprobetool")
	require.NoError(t, err)
	assert.True(t, got.Satisfied)

	hostCfg.Dir = filepath.Join(projectDir, "not-synced-yet")
	got, err = CheckRequirement(t.Context(), &host.Connection{Client: shellClient{}, Host: *hostCfg}, "sh")
	require.NoError(t, err)
	assert.True(t, got.Satisfied)
}

type brokenClient struct {
	sshutil.SSHClient
	err error
}

func (c brokenClient) Exec(string) ([]byte, []byte, int, error) { return nil, nil, -1, c.err }

// A check that couldn't run says nothing about the tool, so it isn't missing.
// The code is the client's: a session that can't open is the connection's
// failure, a command that can't start on a local host isn't.
func TestCheckAll_CheckThatCannotRunIsAnError(t *testing.T) {
	tests := []struct {
		name     string
		err      error
		want     string
		wantCode string
	}{
		{"connection lost", sshutil.ErrConnectionLost, "Lost the connection while checking for jq", rrerrors.ErrSSH},
		{"no session", rrerrors.WrapWithCode(io.EOF, rrerrors.ErrSSH, "Couldn't create an SSH session", ""), "Couldn't check for jq on the host", rrerrors.ErrSSH},
		{"local command can't start", rrerrors.WrapWithCode(os.ErrNotExist, rrerrors.ErrExec, "Couldn't run it", ""), "Couldn't check for jq on the host", rrerrors.ErrExec},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cache := NewCache()
			_, err := CheckAll(t.Context(), &host.Connection{Name: "mini", Client: brokenClient{err: tt.err}}, []string{"jq"}, cache)

			var structured *rrerrors.Error
			require.ErrorAs(t, err, &structured)
			assert.Equal(t, tt.want, structured.Message)
			assert.Equal(t, tt.wantCode, structured.Code)
			require.ErrorIs(t, err, tt.err)

			_, cached := cache.Get("mini", "jq")
			assert.False(t, cached)
		})
	}
}

// hungClient never answers.
type hungClient struct{ sshutil.SSHClient }

func (hungClient) Exec(string) ([]byte, []byte, int, error) { select {} }
func (hungClient) Close() error                             { return nil }

func TestCheckAll_HungHostEnds(t *testing.T) {
	defer func(old time.Duration) { checkLimit = old }(checkLimit)
	checkLimit = 20 * time.Millisecond

	_, err := CheckAll(t.Context(), &host.Connection{Name: "mini", Client: hungClient{}}, []string{"jq", "go"}, NewCache())

	require.ErrorIs(t, err, sshutil.ErrNoAnswer)
	assert.True(t, rrerrors.IsCode(err, rrerrors.ErrSSH), "got %v", err)
	assert.Contains(t, err.Error(), "'mini' didn't answer")
}
