package util

import (
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testSavedID = "0123456789abcdef0123456789abcdef"

var wholeSavedIDRe = regexp.MustCompile(`^[0-9a-f]{32}$`)

func savedIDPath(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "id")
}

func TestSavedID_CreatesOneAndKeepsIt(t *testing.T) {
	path := savedIDPath(t)
	first := SavedID(path)
	require.Regexp(t, wholeSavedIDRe, first)
	assert.Equal(t, first, SavedID(path), "the next rr process gets the same ID")
	assert.NotEqual(t, first, SavedID(savedIDPath(t)), "each file has its own ID")
}

// Every user of a shared clone has to read the same ID, as far as the umask
// lets them.
func TestSavedID_IsReadableByOtherUsers(t *testing.T) {
	path := savedIDPath(t)
	require.NotEmpty(t, SavedID(path))
	readable := filepath.Join(t.TempDir(), "readable")
	require.NoError(t, os.WriteFile(readable, nil, 0o644)) // #nosec G306 -- the mode is what's compared

	got, err := os.Stat(path)
	require.NoError(t, err)
	want, err := os.Stat(readable)
	require.NoError(t, err)
	assert.Equal(t, want.Mode(), got.Mode())
}

func TestSavedID_LeavesAnExistingIDAlone(t *testing.T) {
	path := savedIDPath(t)
	require.NoError(t, os.WriteFile(path, []byte(testSavedID+"\n"), 0o600))

	assert.Equal(t, testSavedID, SavedID(path))

	content, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, testSavedID+"\n", string(content))
}

func TestSavedID_RepairsADamagedFile(t *testing.T) {
	tests := []struct {
		name    string
		content string
	}{
		{name: "empty", content: ""},
		{name: "cut short, with no newline", content: testSavedID[:20]},
		{name: "too long", content: testSavedID + "0\n"},
		{name: "right length but not hex", content: "zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz\n"},
		{name: "binary", content: "\x00\xff\x00\xff"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := savedIDPath(t)
			require.NoError(t, os.WriteFile(path, []byte(tt.content), 0o600))

			repaired := SavedID(path)
			require.Regexp(t, wholeSavedIDRe, repaired)
			assert.Equal(t, repaired, SavedID(path), "the repair is saved")
		})
	}
}

// An ID that isn't saved is worse than none: it would match nothing later.
func TestSavedID_EmptyWhenItCannotBeSaved(t *testing.T) {
	dir := t.TempDir()
	assert.Empty(t, SavedID(filepath.Join(dir, "missing", "id")), "no such directory")
	assert.NoDirExists(t, filepath.Join(dir, "missing"))
	assert.Empty(t, SavedID(dir), "the path is a directory")
}

func TestSavedID_ConcurrentStartsAgree(t *testing.T) {
	const starts = 32
	for name, damage := range map[string]string{"no file yet": "", "damaged file": "damaged"} {
		t.Run(name, func(t *testing.T) {
			path := savedIDPath(t)
			if damage != "" {
				require.NoError(t, os.WriteFile(path, []byte(damage), 0o600))
			}

			ids := make([]string, starts)
			begin := make(chan struct{})
			var wg sync.WaitGroup
			for i := range ids {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-begin
					ids[i] = SavedID(path)
				}()
			}
			close(begin)
			wg.Wait()

			saved := SavedID(path)
			require.Regexp(t, wholeSavedIDRe, saved)
			for _, id := range ids {
				assert.Equal(t, saved, id)
			}
		})
	}
}

// The order the concurrent test can't force: this process found no ID, another
// one saved its own, and only then does this one write.
func TestSavedID_LateStartKeepsTheFirstID(t *testing.T) {
	path := savedIDPath(t)
	require.NoError(t, os.WriteFile(path, []byte(testSavedID+"\n"), 0o600))

	require.NoError(t, appendNewID(path))
	assert.Equal(t, testSavedID, SavedID(path))
}
