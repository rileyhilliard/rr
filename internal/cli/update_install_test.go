package cli

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	stderrors "errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/errors"
)

const (
	oldBinary = "old rr"
	newBinary = "new rr"

	// holdStdinEnv makes TestUpdateHoldStdin block, so a copy of the test
	// binary can stand in for a running rr.
	holdStdinEnv = "RR_TEST_UPDATE_HOLD_STDIN"

	// holdStdinReady is what TestUpdateHoldStdin prints once it runs.
	holdStdinReady = "ready"
)

// fakeRelease serves a release's files over HTTP and records the names that
// were requested.
type fakeRelease struct {
	*githubReleaseWithAssets

	mu        sync.Mutex
	requested []string
}

// newFakeRelease publishes files, keyed by asset name. A nil body is listed in
// the release but returns 404.
func newFakeRelease(t *testing.T, files map[string][]byte) *fakeRelease {
	t.Helper()
	release := &fakeRelease{githubReleaseWithAssets: &githubReleaseWithAssets{
		TagName: "v9.9.9",
		HTMLURL: "https://example.test/release",
	}}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := filepath.Base(r.URL.Path)
		release.mu.Lock()
		release.requested = append(release.requested, name)
		release.mu.Unlock()

		body := files[name]
		if body == nil {
			http.NotFound(w, r)
			return
		}
		_, err := w.Write(body)
		assert.NoError(t, err)
	}))
	t.Cleanup(server.Close)

	for name := range files {
		release.Assets = append(release.Assets, githubReleaseAsset{Name: name, DownloadURL: server.URL + "/" + name})
	}
	return release
}

// requests returns the asset names requested so far.
func (r *fakeRelease) requests() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.requested...)
}

// releaseArchive is a tar.gz with one file, like a release archive.
func releaseArchive(t *testing.T, name, content string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(content))}))
	_, err := tw.Write([]byte(content))
	require.NoError(t, err)
	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())
	return buf.Bytes()
}

// checksumLine is one checksums.txt line, in the format GoReleaser writes.
func checksumLine(data []byte, name string) string {
	return fmt.Sprintf("%x  %s\n", sha256.Sum256(data), name)
}

// forceUpdate runs a forced update of binaryPath to release.
func forceUpdate(t *testing.T, release *fakeRelease, binaryPath string) error {
	t.Helper()
	var err error
	captureStdout(t, func() {
		err = runUpdate(UpdateOptions{Force: true}, updateEnv{
			goos:         "linux",
			fetchRelease: func() (*githubReleaseWithAssets, error) { return release.githubReleaseWithAssets, nil },
			binaryPath:   func() (string, error) { return binaryPath, nil },
		})
	})
	return err
}

// installOldBinary puts an rr with oldBinary as its content in a new directory.
func installOldBinary(t *testing.T, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "rr")
	require.NoError(t, os.WriteFile(path, []byte(oldBinary), mode))
	return path
}

// assertInstalled checks that path has content and is alone in its directory,
// so no temp file was left behind.
func assertInstalled(t *testing.T, path, content string) {
	t.Helper()
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, content, string(got))

	entries, err := os.ReadDir(filepath.Dir(path))
	require.NoError(t, err)
	assert.Len(t, entries, 1, "only rr stays in the install directory: %v", entries)
}

// assertUpdated checks that the new binary is at path, alone in its directory,
// and that every user can run it.
func assertUpdated(t *testing.T, path string) {
	t.Helper()
	assertInstalled(t, path, newBinary)
	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o755), info.Mode())
}

func TestUpdateInstallsOnlyVerifiedDownloads(t *testing.T) {
	archiveName := getAssetName()
	archive := releaseArchive(t, "rr", newBinary)
	otherEntry := checksumLine([]byte("other"), "rr_plan9_mips.tar.gz")
	goodSums := []byte(otherEntry + checksumLine(archive, archiveName))

	tests := []struct {
		name         string
		files        map[string][]byte
		wantErr      []string // substrings of the error; nil for success
		notInErr     string   // substring the error must not have; "" to skip
		wantRequests []string
	}{
		{
			name:         "matching checksum",
			files:        map[string][]byte{archiveName: archive, "checksums.txt": goodSums},
			wantRequests: []string{"checksums.txt", archiveName},
		},
		{
			name: "checksum mismatch",
			files: map[string][]byte{
				archiveName:     archive,
				"checksums.txt": []byte(checksumLine([]byte("other"), archiveName)),
			},
			wantErr: []string{
				archiveName + " doesn't match",
				fmt.Sprintf("%x", sha256.Sum256(archive)),
				fmt.Sprintf("%x", sha256.Sum256([]byte("other"))),
			},
			wantRequests: []string{"checksums.txt", archiveName},
		},
		{
			name: "no entry for this archive, only a similar name",
			files: map[string][]byte{
				archiveName:     archive,
				"checksums.txt": []byte(otherEntry + checksumLine(archive, archiveName+".sbom")),
			},
			wantErr:      []string{"checksums.txt has no entry for " + archiveName},
			wantRequests: []string{"checksums.txt"},
		},
		{
			name:    "release without checksums.txt",
			files:   map[string][]byte{archiveName: archive},
			wantErr: []string{"has no checksums.txt"},
		},
		{
			name:  "checksums.txt can't be downloaded",
			files: map[string][]byte{archiveName: archive, "checksums.txt": nil},
			wantErr: []string{
				"GitHub returned 404 Not Found for checksums.txt",
				"Try again later",
				"https://github.com/rileyhilliard/rr/releases",
			},
			notInErr:     "internet connection",
			wantRequests: []string{"checksums.txt"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			release := newFakeRelease(t, tt.files)
			binaryPath := installOldBinary(t, 0o755)

			err := forceUpdate(t, release, binaryPath)

			assert.Equal(t, tt.wantRequests, release.requests())
			if tt.wantErr == nil {
				require.NoError(t, err)
				assertUpdated(t, binaryPath)
				return
			}
			assertInstalled(t, binaryPath, oldBinary)
			require.Error(t, err)
			assert.True(t, errors.IsCode(err, errors.ErrExec), "got %v", err)
			for _, want := range tt.wantErr {
				assert.Contains(t, err.Error(), want)
			}
			if tt.notInErr != "" {
				assert.NotContains(t, err.Error(), tt.notInErr)
			}
		})
	}
}

// verifiedRelease is a release whose archive has file as its only entry and
// whose checksums match.
func verifiedRelease(t *testing.T, file string) *fakeRelease {
	t.Helper()
	archive := releaseArchive(t, file, newBinary)
	return newFakeRelease(t, map[string][]byte{
		getAssetName():  archive,
		"checksums.txt": []byte(checksumLine(archive, getAssetName())),
	})
}

// A read-only binary in a writable directory can be replaced: the update
// renames a new file over it and never writes to the old one.
func TestUpdateReplacesReadOnlyBinary(t *testing.T) {
	binaryPath := installOldBinary(t, 0o555)

	require.NoError(t, forceUpdate(t, verifiedRelease(t, "rr"), binaryPath))

	assertUpdated(t, binaryPath)
}

// Linux refuses to open a running program for writing (ETXTBSY), which is
// how every rr update runs.
func TestUpdateReplacesRunningBinary(t *testing.T) {
	self, err := os.Executable()
	require.NoError(t, err)
	program, err := os.ReadFile(self)
	require.NoError(t, err)
	binaryPath := filepath.Join(t.TempDir(), "rr")
	require.NoError(t, os.WriteFile(binaryPath, program, 0o755)) // #nosec G306 -- test binary must be executable

	running := exec.CommandContext(t.Context(), binaryPath, "-test.run=^TestUpdateHoldStdin$")
	running.Env = append(os.Environ(), holdStdinEnv+"=1")
	stdin, err := running.StdinPipe()
	require.NoError(t, err)
	stdout, err := running.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, running.Start())
	t.Cleanup(func() {
		_ = stdin.Close()
		_ = running.Wait() // t.Context has ended, so this may report the kill
	})
	// macOS can hang a program for good when its file is replaced before it
	// has loaded, so wait until this one runs.
	_, err = io.ReadFull(stdout, make([]byte, len(holdStdinReady)))
	require.NoError(t, err)

	require.NoError(t, forceUpdate(t, verifiedRelease(t, "rr"), binaryPath))

	assertUpdated(t, binaryPath)
}

// TestUpdateHoldStdin is the program TestUpdateReplacesRunningBinary runs. It
// exits when its stdin closes, which also happens if its parent dies.
func TestUpdateHoldStdin(t *testing.T) {
	if os.Getenv(holdStdinEnv) == "" {
		return
	}
	fmt.Print(holdStdinReady)
	_, err := io.Copy(io.Discard, os.Stdin)
	require.NoError(t, err)
}

// An interrupted update under sudo can leave a file the next one can't write.
// A directory stands in for it, since root could write to a file.
func TestUpdateIgnoresLeftoverTempFile(t *testing.T) {
	binaryPath := installOldBinary(t, 0o755)
	require.NoError(t, os.Mkdir(binaryPath+".tmp", 0o755))

	require.NoError(t, forceUpdate(t, verifiedRelease(t, "rr"), binaryPath))

	got, err := os.ReadFile(binaryPath)
	require.NoError(t, err)
	assert.Equal(t, newBinary, string(got))
}

func TestUpdateReplaceRefused(t *testing.T) {
	// A file can't be renamed over a directory, even by root.
	binaryPath := filepath.Join(t.TempDir(), "rr")
	require.NoError(t, os.Mkdir(binaryPath, 0o755))

	err := forceUpdate(t, verifiedRelease(t, "rr"), binaryPath)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "Couldn't replace "+binaryPath)
	assert.Contains(t, err.Error(), "another user")
	assert.Contains(t, err.Error(), "sticky")
	assert.Contains(t, err.Error(), "sudo rr update")
	assert.NotContains(t, err.Error(), "currently running")
	entries, err := os.ReadDir(filepath.Dir(binaryPath))
	require.NoError(t, err)
	assert.Len(t, entries, 1, "the temp file is removed: %v", entries)
}

func TestUpdateUnwritableDirectory(t *testing.T) {
	// A missing directory can't be written to, even by root.
	dir := filepath.Join(t.TempDir(), "missing")
	release := verifiedRelease(t, "rr")

	err := forceUpdate(t, release, filepath.Join(dir, "rr"))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "Can't write to "+dir)
	assert.Contains(t, err.Error(), "sudo")
	assert.Empty(t, release.requests(), "nothing is downloaded when it can't be installed")
}

func TestUpdateUnsupportedOnWindows(t *testing.T) {
	binaryPath := installOldBinary(t, 0o755)

	err := runUpdate(UpdateOptions{Force: true}, updateEnv{
		goos: "windows",
		fetchRelease: func() (*githubReleaseWithAssets, error) {
			t.Error("the release was fetched")
			return nil, stderrors.New("unreachable")
		},
		binaryPath: func() (string, error) { return binaryPath, nil },
	})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "isn't supported on Windows")
	assert.Contains(t, err.Error(), "https://github.com/rileyhilliard/rr/releases")
	assert.Contains(t, err.Error(), "WSL")
	assertInstalled(t, binaryPath, oldBinary)
}

// The main package is in cmd/rr, so 'go install' of the module root fails.
func TestUpdateSuggestsWorkingGoInstall(t *testing.T) {
	tests := []struct {
		name       string
		release    *fakeRelease
		binaryPath func() (string, error)
	}{
		{
			name:       "binary not found",
			release:    verifiedRelease(t, "rr"),
			binaryPath: func() (string, error) { return "", stderrors.New("no path") },
		},
		{
			name:    "no build for this platform",
			release: newFakeRelease(t, map[string][]byte{"rr_plan9_mips.tar.gz": nil}),
		},
		{
			name:    "archive without rr",
			release: verifiedRelease(t, "README.md"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oldPath := installOldBinary(t, 0o755)
			binaryPath := tt.binaryPath
			if binaryPath == nil {
				binaryPath = func() (string, error) { return oldPath, nil }
			}

			var err error
			captureStdout(t, func() {
				err = runUpdate(UpdateOptions{Force: true}, updateEnv{
					goos:         "linux",
					fetchRelease: func() (*githubReleaseWithAssets, error) { return tt.release.githubReleaseWithAssets, nil },
					binaryPath:   binaryPath,
				})
			})

			require.Error(t, err)
			assert.Contains(t, err.Error(), "go install github.com/rileyhilliard/rr/cmd/rr@latest")
			assertInstalled(t, oldPath, oldBinary)
		})
	}
}
