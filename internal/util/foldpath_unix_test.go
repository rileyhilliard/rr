//go:build !windows

package util

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"unicode"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/text/unicode/norm"
)

// Names that this machine's disk takes for one have to be one for rr. It tries
// every character that Unicode says has another form.
func TestFoldPath_GoesAsFarAsTheDisk(t *testing.T) {
	dir := t.TempDir()
	firstOf := map[uint64]string{}
	for r := rune('0'); r < 0x1F000; r++ {
		name := "a" + string(r)
		if unicode.SimpleFold(r) == r && norm.NFKD.String(name) == name {
			continue
		}
		file, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			continue // the disk doesn't take such a name
		}
		stat, err := file.Stat()
		require.NoError(t, err)
		require.NoError(t, file.Close())
		inode := stat.Sys().(*syscall.Stat_t).Ino
		if first, taken := firstOf[inode]; taken {
			assert.Equal(t, FoldPath(first), FoldPath(name), "%+q and %+q", first, name)
		} else {
			firstOf[inode] = name
		}
	}
	assert.NotEmpty(t, firstOf)
}
