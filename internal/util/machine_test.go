package util

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMachineID(t *testing.T) {
	id := MachineID()
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skipf("no machine ID source on %s", runtime.GOOS)
	}
	if id == "" {
		// Containers often have no /etc/machine-id; callers fall back to
		// the hostname.
		t.Skip("no machine ID available on this system")
	}
	assert.Regexp(t, regexp.MustCompile(`^[0-9a-f]{16}$`), id, "a short hash, never the raw hardware ID")
	assert.Equal(t, id, MachineID(), "stable across calls")
}

func TestFirstMachineID(t *testing.T) {
	const missing = "missing"
	tests := []struct {
		name  string
		files []string // content of each file in order, or missing
		want  string
	}{
		{name: "an ID", files: []string{"abc123\n", "def456\n"}, want: "abc123"},
		{name: "no files", files: []string{missing, missing}, want: ""},
		{name: "empty, then an ID", files: []string{"", "def456\n"}, want: "def456"},
		{name: "an image that never booted", files: []string{"uninitialized\n", missing}, want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			var paths []string
			for i, content := range tt.files {
				path := filepath.Join(dir, strconv.Itoa(i))
				paths = append(paths, path)
				if content != missing {
					require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
				}
			}
			assert.Equal(t, tt.want, firstMachineID(paths...))
		})
	}
}
