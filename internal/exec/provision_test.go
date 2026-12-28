package exec

import (
	"os"
	osexec "os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetToolInstaller(t *testing.T) {
	tests := []struct {
		name     string
		toolName string
		wantOk   bool
	}{
		{
			name:     "go is supported",
			toolName: "go",
			wantOk:   true,
		},
		{
			name:     "node is supported",
			toolName: "node",
			wantOk:   true,
		},
		{
			name:     "npm is supported",
			toolName: "npm",
			wantOk:   true,
		},
		{
			name:     "python is supported",
			toolName: "python",
			wantOk:   true,
		},
		{
			name:     "cargo is supported",
			toolName: "cargo",
			wantOk:   true,
		},
		{
			name:     "make is supported",
			toolName: "make",
			wantOk:   true,
		},
		{
			name:     "unknown tool not supported",
			toolName: "unknowntool123",
			wantOk:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			installer, ok := GetToolInstaller(tt.toolName)
			assert.Equal(t, tt.wantOk, ok)
			if ok {
				assert.Equal(t, tt.toolName, installer.Name)
			}
		})
	}
}

func TestCanInstallTool(t *testing.T) {
	assert.True(t, CanInstallTool("go"))
	assert.True(t, CanInstallTool("node"))
	assert.True(t, CanInstallTool("python"))
	assert.False(t, CanInstallTool("unknowntool"))
}

func TestToolInstaller_HasDarwinAndLinux(t *testing.T) {
	// Verify all registered tools have both darwin and linux installers
	for name, installer := range toolInstallers {
		t.Run(name, func(t *testing.T) {
			assert.NotEmpty(t, installer.Installers["darwin"], "missing darwin installer for %s", name)
			assert.NotEmpty(t, installer.Installers["linux"], "missing linux installer for %s", name)
		})
	}
}

func TestGetInstallCommandDescription(t *testing.T) {
	tests := []struct {
		name     string
		toolName string
		osName   string
		wantSub  string // expect description to contain this
	}{
		{
			name:     "go on darwin",
			toolName: "go",
			osName:   "darwin",
			wantSub:  "brew install",
		},
		{
			name:     "cargo on linux",
			toolName: "cargo",
			osName:   "linux",
			wantSub:  "rustup",
		},
		{
			name:     "make on darwin",
			toolName: "make",
			osName:   "darwin",
			wantSub:  "make", // Returns simplified description
		},
		{
			name:     "kubectl on linux",
			toolName: "kubectl",
			osName:   "linux",
			wantSub:  "kubectl (official download)",
		},
		{
			name:     "aws on linux",
			toolName: "aws",
			osName:   "linux",
			wantSub:  "aws (official download)",
		},
		{
			name:     "unknown tool",
			toolName: "unknowntool",
			osName:   "darwin",
			wantSub:  "", // should return empty
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			desc := GetInstallCommandDescription(tt.toolName, tt.osName)
			if tt.wantSub == "" {
				assert.Empty(t, desc)
			} else {
				assert.Contains(t, desc, tt.wantSub)
			}
		})
	}
}

// runInstallerWithStubs runs an installer command in shell with every external
// program replaced by a stub, so nothing is downloaded or installed. It returns
// the stubbed curl's call log, one call per line, and the script's stderr.
// shellArgs go before the command and have to keep the shell from reading
// startup files, which could put the real programs back on PATH.
func runInstallerWithStubs(t *testing.T, installCmd, cpu, shell string, shellArgs ...string) (curlCalls []string, stderr string, err error) {
	t.Helper()
	shellPath, lookErr := osexec.LookPath(shell)
	if lookErr != nil {
		t.Skip(shell + " not available")
	}
	sh, lookErr := osexec.LookPath("sh")
	require.NoError(t, lookErr)

	stubDir := t.TempDir()
	logFile := filepath.Join(t.TempDir(), "curl.log")
	stubs := map[string]string{
		"uname": "echo " + cpu,
		"curl":  `case "$*" in *stable.txt*) echo v1.30.0;; *) echo "curl $*" >> "` + logFile + `";; esac`,
		"sudo":  "exit 0",
		"chmod": "exit 0",
		"unzip": "exit 0",
		"rm":    "exit 0",
	}
	for name, body := range stubs {
		require.NoError(t, os.WriteFile(filepath.Join(stubDir, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755))
	}

	require.NoError(t, os.Symlink(sh, filepath.Join(stubDir, "sh")))

	cmd := osexec.Command(shellPath, append(shellArgs, installCmd)...)
	cmd.Dir = t.TempDir()
	cmd.Env = []string{"PATH=" + stubDir}
	var errBuf strings.Builder
	cmd.Stderr = &errBuf
	err = cmd.Run()

	if logged, readErr := os.ReadFile(logFile); readErr == nil {
		curlCalls = strings.Split(strings.TrimSpace(string(logged)), "\n")
	}
	return curlCalls, errBuf.String(), err
}

func TestInstallers_DownloadTheHostsOwnArchitecture(t *testing.T) {
	tests := []struct {
		name    string
		tool    string
		os      string
		cpu     string
		wantURL string
	}{
		{"kubectl linux x86_64", "kubectl", "linux", "x86_64", "https://dl.k8s.io/release/v1.30.0/bin/linux/amd64/kubectl"},
		{"kubectl linux aarch64", "kubectl", "linux", "aarch64", "https://dl.k8s.io/release/v1.30.0/bin/linux/arm64/kubectl"},
		{"kubectl linux arm64 spelling", "kubectl", "linux", "arm64", "https://dl.k8s.io/release/v1.30.0/bin/linux/arm64/kubectl"},
		{"kubectl darwin arm64", "kubectl", "darwin", "arm64", "https://dl.k8s.io/release/v1.30.0/bin/darwin/arm64/kubectl"},
		{"kubectl darwin intel", "kubectl", "darwin", "x86_64", "https://dl.k8s.io/release/v1.30.0/bin/darwin/amd64/kubectl"},
		{"aws linux x86_64", "aws", "linux", "x86_64", "https://awscli.amazonaws.com/awscli-exe-linux-x86_64.zip"},
		{"aws linux aarch64", "aws", "linux", "aarch64", "https://awscli.amazonaws.com/awscli-exe-linux-aarch64.zip"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			installer, ok := GetToolInstaller(tt.tool)
			require.True(t, ok)

			calls, stderr, err := runInstallerWithStubs(t, installer.Installers[tt.os], tt.cpu, "bash", "-c")

			require.NoError(t, err, stderr)
			require.Len(t, calls, 1)
			assert.Contains(t, calls[0], tt.wantURL)
			assert.Regexp(t, `^curl -f\S* `, calls[0], "download must fail on an HTTP error instead of saving the error page")
		})
	}
}

// The login shell runs the installer, and it can be one that doesn't know
// POSIX syntax.
func TestInstallers_LinuxRunsInANonPOSIXLoginShell(t *testing.T) {
	shells := map[string][]string{
		"tcsh": {"-f", "-c"},
		"fish": {"--no-config", "-c"},
	}
	for shell, args := range shells {
		for _, tool := range []string{"kubectl", "aws"} {
			t.Run(shell+" "+tool, func(t *testing.T) {
				installer, ok := GetToolInstaller(tool)
				require.True(t, ok)

				calls, stderr, err := runInstallerWithStubs(t, installer.Installers["linux"], "aarch64", shell, args...)

				require.NoError(t, err, stderr)
				require.Len(t, calls, 1)
				assert.Regexp(t, `arm64|aarch64`, calls[0])
			})
		}
	}
}

func TestInstallers_AwsMacPkgFailsOnHTTPError(t *testing.T) {
	installer, ok := GetToolInstaller("aws")
	require.True(t, ok)

	calls, stderr, err := runInstallerWithStubs(t, installer.Installers["darwin"], "arm64", "bash", "-c")

	require.NoError(t, err, stderr)
	require.Len(t, calls, 1)
	assert.Regexp(t, `^curl -f .*AWSCLIV2\.pkg`, calls[0])
}

func TestInstallers_UnknownCPUStopsBeforeDownloading(t *testing.T) {
	tests := []struct {
		tool string
		os   string
	}{
		{"kubectl", "linux"},
		{"kubectl", "darwin"},
		{"aws", "linux"},
	}

	for _, tt := range tests {
		t.Run(tt.tool+" "+tt.os, func(t *testing.T) {
			installer, ok := GetToolInstaller(tt.tool)
			require.True(t, ok)

			calls, stderr, err := runInstallerWithStubs(t, installer.Installers[tt.os], "riscv64", "bash", "-c")

			require.Error(t, err)
			assert.Empty(t, calls)
			assert.Contains(t, stderr, "riscv64")
		})
	}
}
