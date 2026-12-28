// Package scripts tests the shell scripts in this directory.
package scripts

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	oldRR = "old rr"

	// newRR stands in for the released binary. Like the real one, it has a
	// version command and no --version flag.
	newRR = "#!/bin/sh\n[ \"$1\" = version ] || { echo \"unknown flag: $1\" >&2; exit 1; }\necho \"rr v9.9.9\"\n"

	archiveName = "rr_linux_amd64.tar.gz"
	releaseJSON = "{\n  \"tag_name\": \"v9.9.9\",\n  \"name\": \"v9.9.9\"\n}\n"

	// curlStub serves $RELEASE_FILES by the last part of the URL. For a missing
	// file it does what curl does with a 404: exit 22 with -f, and otherwise
	// succeed with the error page as the body.
	curlStub = `#!/bin/sh
fail= out=/dev/stdout url=
while [ $# -gt 0 ]; do
  case "$1" in
    -o) out=$2; shift ;;
    -*f*) fail=1 ;;
    -*) ;;
    *) url=$1 ;;
  esac
  shift
done
file="$RELEASE_FILES/${url##*/}"
if [ -f "$file" ]; then cat "$file" > "$out"; exit; fi
[ -z "$fail" ] || { echo "curl: (22) 404" >&2; exit 22; }
echo "Not Found" > "$out"
`

	// unameStub fixes the platform, so the archive name is the same everywhere.
	unameStub = "#!/bin/sh\ncase \"$1\" in -s) echo Linux ;; -m) echo x86_64 ;; esac\n"

	// sudoStub fails, so a test can never write outside its temp directories.
	sudoStub = "#!/bin/sh\necho \"sudo was called: $*\" >&2\nexit 1\n"
)

// writeFiles writes files, keyed by name, into a new directory.
func writeFiles(t *testing.T, files map[string][]byte) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), content, 0o755)) // #nosec G306 -- stub commands must be executable
	}
	return dir
}

// tarGz is an archive laid out like a release: rr beside other files.
func tarGz(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, file := range []struct{ name, content string }{
		{"README.md", "readme"},
		{"completions/rr.bash", "completions"},
		{"rr", newRR},
	} {
		header := &tar.Header{Name: file.name, Mode: 0o755, Size: int64(len(file.content)), ModTime: time.Unix(1_700_000_000, 0)}
		require.NoError(t, tw.WriteHeader(header))
		_, err := tw.Write([]byte(file.content))
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())
	return buf.Bytes()
}

// installResult is what one installer run printed, returned and left behind.
type installResult struct {
	stdout, stderr string
	err            error
	installed      string // content of rr in the install directory
}

// runInstaller pipes install.sh to bash the way the README does, over an
// existing rr in a temp install directory. path is the command search path
// after the stubs.
func runInstaller(t *testing.T, releaseFiles, stubs map[string][]byte, path string) installResult {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("install.sh supports macOS and Linux")
	}
	script, err := os.ReadFile("install.sh")
	require.NoError(t, err)
	bash, err := exec.LookPath("bash")
	require.NoError(t, err)

	commands := map[string][]byte{"curl": []byte(curlStub), "uname": []byte(unameStub), "sudo": []byte(sudoStub)}
	for name, content := range stubs {
		commands[name] = content
	}
	installDir := writeFiles(t, map[string][]byte{"rr": []byte(oldRR)})

	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, bash)
	cmd.Stdin = bytes.NewReader(script)
	cmd.Dir = t.TempDir()
	cmd.Env = []string{
		"PATH=" + writeFiles(t, commands) + string(os.PathListSeparator) + path,
		"HOME=" + t.TempDir(),
		"TMPDIR=" + t.TempDir(),
		"LC_ALL=C",
		"RELEASE_FILES=" + writeFiles(t, releaseFiles),
		"RR_INSTALL_DIR=" + installDir,
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	runErr := cmd.Run()

	installed, err := os.ReadFile(filepath.Join(installDir, "rr"))
	require.NoError(t, err)
	entries, err := os.ReadDir(installDir)
	require.NoError(t, err)
	assert.Len(t, entries, 1, "only rr stays in the install directory: %v", entries)
	return installResult{stdout: stdout.String(), stderr: stderr.String(), err: runErr, installed: string(installed)}
}

// assertInstallSucceeded checks that the new rr is installed and was run.
func assertInstallSucceeded(t *testing.T, got installResult) {
	t.Helper()
	require.NoError(t, got.err, "stdout:\n%s\nstderr:\n%s", got.stdout, got.stderr)
	assert.Equal(t, newRR, got.installed)
	assert.Contains(t, got.stdout, "Successfully installed rr v9.9.9\nrr v9.9.9\n")
	assert.Empty(t, got.stderr)
}

// assertInstallRefused checks that the installer failed with message and left
// the old rr alone.
func assertInstallRefused(t *testing.T, got installResult, message string) {
	t.Helper()
	assert.Equal(t, oldRR, got.installed)
	require.Error(t, got.err)
	assert.Contains(t, got.stdout, message)
	assert.NotContains(t, got.stdout, "Successfully installed")
}

// checksumLine is one checksums.txt line, in the format GoReleaser writes.
func checksumLine(data []byte, name string) string {
	return fmt.Sprintf("%x  %s\n", sha256.Sum256(data), name)
}

func TestInstallScript(t *testing.T) {
	archive := tarGz(t)
	otherEntry := checksumLine([]byte("other"), "rr_darwin_arm64.tar.gz")
	goodSums := otherEntry + checksumLine(archive, archiveName)

	tests := []struct {
		name    string
		release map[string][]byte // files besides the release JSON
		wantErr string            // printed message; "" for success
	}{
		{
			name:    "installs a verified download",
			release: map[string][]byte{archiveName: archive, "checksums.txt": []byte(goodSums)},
		},
		{
			name:    "checksum mismatch",
			release: map[string][]byte{archiveName: archive, "checksums.txt": []byte(checksumLine([]byte("other"), archiveName))},
			wantErr: "doesn't match its checksum",
		},
		{
			name:    "no entry for this archive, only a similar name",
			release: map[string][]byte{archiveName: archive, "checksums.txt": []byte(otherEntry + checksumLine(archive, archiveName+".sbom"))},
			wantErr: "checksums.txt has no entry for " + archiveName,
		},
		{
			name:    "no checksums.txt",
			release: map[string][]byte{archiveName: archive},
			wantErr: "Failed to download https://github.com/rileyhilliard/rr/releases/download/v9.9.9/checksums.txt",
		},
		{
			name:    "no archive",
			release: map[string][]byte{"checksums.txt": []byte(goodSums)},
			wantErr: "Failed to download https://github.com/rileyhilliard/rr/releases/download/v9.9.9/" + archiveName,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			files := map[string][]byte{"latest": []byte(releaseJSON)}
			for name, content := range tt.release {
				files[name] = content
			}

			got := runInstaller(t, files, nil, os.Getenv("PATH"))

			if tt.wantErr == "" {
				assertInstallSucceeded(t, got)
				return
			}
			assertInstallRefused(t, got, tt.wantErr)
		})
	}
}

// commandsWithoutSHA256 is a directory with the commands install.sh uses,
// apart from the ones that compute a SHA-256.
func commandsWithoutSHA256(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, name := range []string{
		"sh", "tr", "grep", "cut", "awk", "mktemp", "rm", "cat", "tar", "gzip", "find", "head", "chmod", "mv",
	} {
		target, err := exec.LookPath(name)
		require.NoError(t, err)
		require.NoError(t, os.Symlink(target, filepath.Join(dir, name)))
	}
	return dir
}

func TestInstallScriptSHA256Tool(t *testing.T) {
	archive := tarGz(t)
	sum := fmt.Sprintf("%x", sha256.Sum256(archive))
	files := map[string][]byte{
		"latest":        []byte(releaseJSON),
		archiveName:     archive,
		"checksums.txt": []byte(checksumLine(archive, archiveName)),
	}
	// Each stub prints the right sum only when it's called correctly.
	stub := func(wantArgs string) []byte {
		return []byte(strings.Join([]string{
			"#!/bin/sh",
			`[ "$*" = "` + wantArgs + `" ] || { echo "unexpected arguments: $*" >&2; exit 1; }`,
			`echo "` + sum + `  -"`,
		}, "\n"))
	}

	t.Run("sha256sum", func(t *testing.T) {
		got := runInstaller(t, files, map[string][]byte{"sha256sum": stub("")}, commandsWithoutSHA256(t))
		assertInstallSucceeded(t, got)
	})
	t.Run("shasum", func(t *testing.T) {
		got := runInstaller(t, files, map[string][]byte{"shasum": stub("-a 256")}, commandsWithoutSHA256(t))
		assertInstallSucceeded(t, got)
	})
	t.Run("neither", func(t *testing.T) {
		got := runInstaller(t, files, nil, commandsWithoutSHA256(t))
		assertInstallRefused(t, got, "sha256sum or shasum")
	})
}
