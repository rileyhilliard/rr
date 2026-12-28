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

// installerRun is one run of install.sh.
type installerRun struct {
	releaseFiles map[string][]byte
	stubs        map[string][]byte // added to the curl, uname and sudo stubs
	path         string            // command search path after the stubs; the test's own by default
	installDir   string
}

// installResult is what one installer run printed and returned.
type installResult struct {
	stdout, stderr string
	err            error
	installDir     string
}

// oldInstall is a new directory with only an old rr in it.
func oldInstall(t *testing.T) string {
	t.Helper()
	return writeFiles(t, map[string][]byte{"rr": []byte(oldRR)})
}

// verifiedRelease has the files of a release whose checksums match.
func verifiedRelease(t *testing.T) map[string][]byte {
	t.Helper()
	archive := tarGz(t)
	return map[string][]byte{
		"latest":        []byte(releaseJSON),
		archiveName:     archive,
		"checksums.txt": []byte(checksumLine(archive, archiveName)),
	}
}

// runInstaller pipes install.sh to bash the way the README does. bash runs
// without a login shell or startup files, so the stubs stay first on PATH.
func runInstaller(t *testing.T, run installerRun) installResult {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("install.sh supports macOS and Linux")
	}
	script, err := os.ReadFile("install.sh")
	require.NoError(t, err)
	bash, err := exec.LookPath("bash")
	require.NoError(t, err)

	commands := map[string][]byte{"curl": []byte(curlStub), "uname": []byte(unameStub), "sudo": []byte(sudoStub)}
	for name, content := range run.stubs {
		commands[name] = content
	}
	path := run.path
	if path == "" {
		path = os.Getenv("PATH")
	}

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
		"RELEASE_FILES=" + writeFiles(t, run.releaseFiles),
		"RR_INSTALL_DIR=" + run.installDir,
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err = cmd.Run()
	return installResult{stdout: stdout.String(), stderr: stderr.String(), err: err, installDir: run.installDir}
}

// assertInstalled checks that rr has content and is alone in dir, so no temp
// file was left behind.
func assertInstalled(t *testing.T, dir, content string) {
	t.Helper()
	installed, err := os.ReadFile(filepath.Join(dir, "rr"))
	require.NoError(t, err)
	assert.Equal(t, content, string(installed))

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Len(t, entries, 1, "only rr stays in the install directory: %v", entries)
}

// assertInstallSucceeded checks that the new rr is installed, that every user
// can run it, and that the installer ran it. The empty stderr also shows that
// sudo wasn't called, because its default stub reports that there.
func assertInstallSucceeded(t *testing.T, got installResult) {
	t.Helper()
	require.NoError(t, got.err, "stdout:\n%s\nstderr:\n%s", got.stdout, got.stderr)
	assertInstalled(t, got.installDir, newRR)
	info, err := os.Stat(filepath.Join(got.installDir, "rr"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o755), info.Mode())
	assert.Contains(t, got.stdout, "Successfully installed rr v9.9.9\nrr v9.9.9\n")
	assert.Empty(t, got.stderr)
}

// assertInstallRefused checks that the installer failed with message and left
// the old rr alone.
func assertInstallRefused(t *testing.T, got installResult, message string) {
	t.Helper()
	assertInstalled(t, got.installDir, oldRR)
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

			got := runInstaller(t, installerRun{releaseFiles: files, installDir: oldInstall(t)})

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
		"sh", "tr", "grep", "cut", "awk", "mktemp", "rm", "cat", "tar", "gzip", "find", "head", "cp", "chmod", "mv",
	} {
		target, err := exec.LookPath(name)
		require.NoError(t, err)
		require.NoError(t, os.Symlink(target, filepath.Join(dir, name)))
	}
	return dir
}

func TestInstallScriptSHA256Tool(t *testing.T) {
	files := verifiedRelease(t)
	sum := fmt.Sprintf("%x", sha256.Sum256(files[archiveName]))
	run := func(t *testing.T, stubs map[string][]byte) installResult {
		t.Helper()
		return runInstaller(t, installerRun{
			releaseFiles: files, stubs: stubs, path: commandsWithoutSHA256(t), installDir: oldInstall(t),
		})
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
		got := run(t, map[string][]byte{"sha256sum": stub("")})
		assertInstallSucceeded(t, got)
	})
	t.Run("shasum", func(t *testing.T) {
		got := run(t, map[string][]byte{"shasum": stub("-a 256")})
		assertInstallSucceeded(t, got)
	})
	t.Run("neither", func(t *testing.T) {
		got := run(t, nil)
		assertInstallRefused(t, got, "sha256sum or shasum")
	})
}

func TestInstallScriptMissingDirectory(t *testing.T) {
	t.Run("is created without sudo", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "new home", ".local", "bin")

		got := runInstaller(t, installerRun{releaseFiles: verifiedRelease(t), installDir: dir})

		assertInstallSucceeded(t, got)
		assert.NotContains(t, got.stderr, "sudo was called")
	})

	t.Run("stops before downloading when it can't be created", func(t *testing.T) {
		// Nothing can be created under a regular file, even by root.
		dir := filepath.Join(oldInstall(t), "rr", "bin")

		got := runInstaller(t, installerRun{releaseFiles: verifiedRelease(t), installDir: dir})

		require.Error(t, got.err)
		assert.Contains(t, got.stdout, "Could not create "+dir)
		assert.Contains(t, got.stdout, `sudo mkdir -p "`+dir+`"`)
		assert.Contains(t, got.stdout, "| RR_INSTALL_DIR=~/.local/bin bash")
		assert.NotContains(t, got.stdout, "Downloading")
		assert.NotContains(t, got.stderr, "sudo was called")
	})
}

// The last lines have to work as they stand: rr isn't found when its directory
// isn't on PATH, as with a new ~/.local/bin.
func TestInstallScriptNextStep(t *testing.T) {
	// Shell completion often adds a trailing slash, to either one.
	for name, slash := range map[string]struct{ dir, path string }{
		"directory on PATH":                {},
		"directory with a trailing slash":  {dir: "/"},
		"PATH entry with a trailing slash": {path: "/"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := oldInstall(t)
			path := os.Getenv("PATH") + string(os.PathListSeparator) + dir + slash.path
			got := runInstaller(t, installerRun{releaseFiles: verifiedRelease(t), installDir: dir + slash.dir, path: path})
			assertInstallSucceeded(t, got)
			assert.Contains(t, got.stdout, "Run 'rr --help' to get started")
			assert.NotContains(t, got.stdout, "export PATH")
		})
	}
	t.Run("directory not on PATH", func(t *testing.T) {
		dir := oldInstall(t)
		got := runInstaller(t, installerRun{releaseFiles: verifiedRelease(t), installDir: dir})
		assertInstallSucceeded(t, got)
		assert.Contains(t, got.stdout, `export PATH="`+dir+`:$PATH"`)
	})
}

// A full disk or an interruption while the new rr is written must not damage
// the old one.
func TestInstallScriptKeepsOldBinaryWhenWritingFails(t *testing.T) {
	tests := []struct {
		name  string
		stubs map[string][]byte
	}{
		{
			name:  "copy stops partway",
			stubs: map[string][]byte{"cp": []byte("#!/bin/sh\nfor dest; do :; done\necho partial > \"$dest\"\nexit 1\n")},
		},
		{
			name:  "rename fails",
			stubs: map[string][]byte{"mv": []byte("#!/bin/sh\nexit 1\n")},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := runInstaller(t, installerRun{releaseFiles: verifiedRelease(t), stubs: tt.stubs, installDir: oldInstall(t)})

			assertInstallRefused(t, got, "Could not install rr to "+got.installDir)
		})
	}
}

// With sudo, rr belongs to root, so a user's own programs can't replace a
// command that everyone runs.
func TestInstallScriptSudo(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write to every directory, so the installer never needs sudo")
	}
	dir := oldInstall(t)
	require.NoError(t, os.Chmod(dir, 0o555))                      // #nosec G302 -- a directory needs its execute bits
	t.Cleanup(func() { assert.NoError(t, os.Chmod(dir, 0o755)) }) // #nosec G302 -- as above
	owners := filepath.Join(t.TempDir(), "owners")
	stubs := map[string][]byte{
		// Like root, this can write to the read-only install directory.
		"sudo": []byte("#!/bin/sh\nchmod 755 '" + dir + "'\nAS_ROOT=1 \"$@\"\nstatus=$?\nchmod 555 '" + dir + "'\nexit $status\n"),
		// Only root can give a file away, so the test records the new owner.
		"chown": []byte("#!/bin/sh\n[ -n \"$AS_ROOT\" ] || exit 1\necho \"$1 ${2%/*}\" >> '" + owners + "'\n"),
	}

	got := runInstaller(t, installerRun{releaseFiles: verifiedRelease(t), stubs: stubs, installDir: dir})

	assertInstallSucceeded(t, got)
	assert.Contains(t, got.stdout, "Requesting sudo")
	changed, err := os.ReadFile(owners)
	require.NoError(t, err)
	assert.Equal(t, "0:0 "+dir+"\n", string(changed))
}
