// Package shelltest helps test shell commands in the shells that hosts have.
package shelltest

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/host"
)

// InEach runs test side by side in every shell a host can log in with that this
// machine has.
func InEach(t *testing.T, test func(t *testing.T, shell string)) {
	t.Helper()
	for _, name := range []string{"sh", "dash", "bash", "zsh"} {
		shell, err := exec.LookPath(name)
		if err != nil {
			t.Logf("no %s here", name)
			continue
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			test(t, shell)
		})
	}
}

// Run runs cmd in shell as a host does, and returns its exit code and output.
func Run(t *testing.T, shell, cmd string) (code int, output string) {
	t.Helper()
	command := host.LocalCommand(t.Context(), shell, cmd)
	out, err := command.CombinedOutput()
	if command.ProcessState == nil {
		require.NoError(t, err)
	}
	return command.ProcessState.ExitCode(), string(out)
}

// Fake puts an executable named name in front of the real one until the test ends.
// body is its sh script, which has the real one's path in $REAL.
func Fake(t *testing.T, name, body string) {
	t.Helper()
	realPath, err := exec.LookPath(name)
	require.NoError(t, err)
	bin := t.TempDir()
	script := fmt.Sprintf("#!/bin/sh\nREAL=%q\n%s\n", realPath, body)
	require.NoError(t, os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// DeadPID is the pid of a process that has ended.
func DeadPID(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("true")
	require.NoError(t, cmd.Run())
	return cmd.Process.Pid
}
