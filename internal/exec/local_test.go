package exec

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestExecuteLocal_SimpleCommand(t *testing.T) {
	var stdout, stderr bytes.Buffer

	exitCode, err := ExecuteLocal("echo hello", "", &stdout, &stderr)

	require.NoError(t, err)
	assert.Equal(t, 0, exitCode)
	assert.Equal(t, "hello\n", stdout.String())
	assert.Empty(t, stderr.String())
}

func TestExecuteLocal_CommandWithPipe(t *testing.T) {
	var stdout, stderr bytes.Buffer

	exitCode, err := ExecuteLocal("echo 'hello world' | tr ' ' '_'", "", &stdout, &stderr)

	require.NoError(t, err)
	assert.Equal(t, 0, exitCode)
	assert.Equal(t, "hello_world\n", stdout.String())
}

func TestExecuteLocal_NonZeroExitCode(t *testing.T) {
	var stdout, stderr bytes.Buffer

	exitCode, err := ExecuteLocal("exit 42", "", &stdout, &stderr)

	require.NoError(t, err) // No error - command ran, just had non-zero exit
	assert.Equal(t, 42, exitCode)
}

func TestExecuteLocal_WorkingDirectory(t *testing.T) {
	// Create a temp directory
	tempDir := t.TempDir()

	var stdout, stderr bytes.Buffer

	exitCode, err := ExecuteLocal("pwd", tempDir, &stdout, &stderr)

	require.NoError(t, err)
	assert.Equal(t, 0, exitCode)
	// pwd output should contain the temp dir
	assert.Contains(t, strings.TrimSpace(stdout.String()), filepath.Base(tempDir))
}

// A command that goes by $PWD gets the directory as it was named, like in a shell
// that changed to it, and not where a symlink in it leads.
func TestExecuteLocal_PWDKeepsASymlink(t *testing.T) {
	target := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	require.NoError(t, os.Symlink(target, link))

	var stdout, stderr bytes.Buffer
	exitCode, err := ExecuteLocal(`printf %s "$PWD"`, link, &stdout, &stderr)

	require.NoError(t, err)
	assert.Equal(t, 0, exitCode)
	assert.Equal(t, link, stdout.String())
}

func TestExecuteLocal_StderrOutput(t *testing.T) {
	var stdout, stderr bytes.Buffer

	exitCode, err := ExecuteLocal("echo error >&2", "", &stdout, &stderr)

	require.NoError(t, err)
	assert.Equal(t, 0, exitCode)
	assert.Empty(t, stdout.String())
	assert.Equal(t, "error\n", stderr.String())
}

func TestExecuteLocal_EnvironmentVariables(t *testing.T) {
	var stdout, stderr bytes.Buffer

	// The command should have access to environment variables
	exitCode, err := ExecuteLocal("echo $HOME", "", &stdout, &stderr)

	require.NoError(t, err)
	assert.Equal(t, 0, exitCode)
	assert.NotEmpty(t, stdout.String())
}

func TestExecuteLocal_CommandNotFound(t *testing.T) {
	var stdout, stderr bytes.Buffer

	exitCode, err := ExecuteLocal("this_command_does_not_exist_xyz123", "", &stdout, &stderr)

	// Command should run but exit with non-zero (command not found)
	require.NoError(t, err)
	assert.NotEqual(t, 0, exitCode) // Should be 127 on most shells
}
