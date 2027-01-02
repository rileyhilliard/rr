//go:build !windows

package lock

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
	"unicode"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/text/unicode/norm"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
)

// homeWith is a login directory with the directory app, a symlink link to
// app/src and a directory that can't be entered.
func homeWith(t *testing.T) string {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Join(home, "app", "src"), 0o755))
	require.NoError(t, os.Mkdir(filepath.Join(home, "my app's"), 0o755))
	require.NoError(t, os.Symlink(filepath.Join("app", "src"), filepath.Join(home, "link")))
	require.NoError(t, os.Mkdir(filepath.Join(home, "closed"), 0))
	for link, target := range map[string]string{
		"to new": "new//deep/", "to root": "/no-such-dir/x", "app/to beside": "../beside", "to to new": "to new", "to closed": "closed", "loop": "loop",
	} {
		require.NoError(t, os.Symlink(target, filepath.Join(home, link)))
	}
	t.Setenv("HOME", home) // commands start there, and ~ is there
	return home
}

func TestRealDir(t *testing.T) {
	home := homeWith(t)
	tests := []struct {
		name string
		dir  string
		want string // $home stands for the login directory
	}{
		{"absolute", home + "/app", "$home/app"},
		{"home", "~", "$home"},
		{"in home", "~/app", "$home/app"},
		{"relative", "app", "$home/app"},
		{"none, so the login directory", "", "$home"},
		{"root", "/", "/"},
		{"symlink", "~/link", "$home/app/src"},
		{"out of a symlink", "~/link/..", "$home/app"},
		{"not there yet", "~/new/deep", "$home/new/deep"},
		{"not there yet, in a symlink", "~/link/new", "$home/app/src/new"},
		{"not there yet, in the root", "/no-such-dir/x", "/no-such-dir/x"},
		{"slashes and dots", "~//app/./src///", "$home/app/src"},
		{"dots where nothing is", "~/new/./a/../b/", "$home/new/b"},
		{"back from where nothing is", "~/new/../link", "$home/app/src"},
		{"above the root", "/../..", "/"},
		{"space and quote", "~/my app's/it's $HOME", "$home/my app's/it's $HOME"},
		{"looks like an option", "-P/x", "$home/-P/x"},
		{"symlink to nothing", "~/to new/x", "$home/new/deep/x"},
		{"symlink to nothing, by its full path", "~/to root", "/no-such-dir/x"},
		{"symlink to nothing, above it", "~/app/to beside/..", "$home"},
		{"symlink to a symlink to nothing", "~/to to new", "$home/new/deep"},
		{"symlink to what can't be entered", "~/to closed/x", "$home/closed/x"},
		{"cannot be entered", "~/closed/x", "$home/closed/x"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inEachShell(t, func(t *testing.T, shell string) {
				s := newSharing(t, shell)
				state, err := s.asker(tt.dir).readHostState(s.cfg, tt.dir, nil, true)
				require.NoError(t, err)
				want := tt.want
				if rest, ok := cutHome(tt.want); ok {
					want = home + rest
				}
				assert.Equal(t, want, state.dir)
			})
		})
	}
}

func cutHome(path string) (rest string, ok bool) {
	const placeholder = "$home"
	if len(path) < len(placeholder) || path[:len(placeholder)] != placeholder {
		return "", false
	}
	return path[len(placeholder):], true
}

// On a disk that ignores case, App and app are one directory.
func TestRealDir_OneNameWhateverTheCase(t *testing.T) {
	home := homeWith(t)
	if _, err := os.Stat(filepath.Join(home, "APP")); err != nil {
		t.Skip("this disk tells APP from app")
	}
	inEachShell(t, func(t *testing.T, shell string) {
		s := newSharing(t, shell)
		state, err := s.asker("~/APP/Src").readHostState(s.cfg, "~/APP/Src", nil, true)
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(home, "app", "src"), state.dir)
	})
}

// A relative directory means nothing when the login directory is gone. Guessing
// could put two runs into one directory.
func TestRealDir_Unknown(t *testing.T) {
	inEachShell(t, func(t *testing.T, shell string) {
		s := newSharing(t, shell)
		a := startingWith("mkdir \"$PWD/gone.$$\" && cd \"$PWD/gone.$$\" && rmdir \"$PWD\"\n", s.asker("app"))
		_, err := a.readHostState(s.cfg, "app", nil, true)
		require.True(t, errors.IsCode(err, errors.ErrLockFailed), "got %v", err)
		assert.Contains(t, err.Error(), `Couldn't tell which directory "app" is on dev`)
	})
}

// The kernel refuses such a path too, so nothing can run there.
func TestRealDir_SymlinkToItself(t *testing.T) {
	homeWith(t)
	inEachShell(t, func(t *testing.T, shell string) {
		s := newSharing(t, shell)
		_, err := s.asker("~/loop").readHostState(s.cfg, "~/loop", nil, true)
		assert.True(t, errors.IsCode(err, errors.ErrLockFailed), "got %v", err)
	})
}

// Two projects whose names differ only in case start together on a new host.
// Their directory isn't there yet, so nothing tells whether it's one or two.
func TestSameDir_WhateverTheCase(t *testing.T) {
	home := homeWith(t)
	cfg, _ := freeLocalLock(t, time.Second)
	hold(t, cfg, slotsIn("~/x/Cold0", 3))

	other := slotsIn("~/x/cold0", 3)
	wait := refused(t, cfg, other)
	assert.Equal(t, WaitSameDir, wait.Reason)
	require.NotNil(t, wait.Conflict)
	assert.Equal(t, "~/x/Cold0", wait.Conflict.Dir)
	assert.Zero(t, freeSlotsFor(t, cfg, other))
	assert.NoDirExists(t, filepath.Join(home, "x"), "rr doesn't make a directory to find that out")
	assert.Equal(t, dirKey("/x/Cold0"), dirKey("/x/cold0"))

	hold(t, cfg, slotsIn("~/x/cold1", 3)) // another directory still gets in
}

// A run in line for a directory keeps its turn before one with another spelling.
func TestSameDir_WhateverTheCaseInLine(t *testing.T) {
	cfg, _ := freeLocalLock(t, time.Second)
	hold(t, cfg, slotsIn("/srv/rr/other", 3))
	lineUp(t, cfg, nil, slotsIn("/srv/rr/Cold0", 3))
	assert.Equal(t, WaitInLine, refused(t, cfg, slotsIn("/srv/rr/cold0", 3)).Reason)
}

// A disk can take two spellings for one name. The first run of a project has no
// directory on the host yet, and still has to keep the other spelling out.
func TestSameDir_WhateverTheUnicodeSpelling(t *testing.T) {
	for name, dirs := range map[string][2]string{
		"accent of its own":     {"~/x/caf\u00e9", "~/x/cafe\u0301"},
		"Kelvin sign":           {"~/K", "~/\u212a"},
		"looks like an option":  {"-caf\u00e9", "-cafe\u0301"},
		"one inside the other":  {"~/\u00c9", "~/e\u0301/sub"},
		"two letters for one":   {"~/stra\u00dfe", "~/STRASSE"},
		"small Cherokee letter": {"~/\u13a0", "~/\uab70"},
	} {
		t.Run(name, func(t *testing.T) {
			home := homeWith(t)
			before, err := os.ReadDir(home)
			require.NoError(t, err)
			for _, order := range [][2]string{dirs, {dirs[1], dirs[0]}} {
				cfg, _ := freeLocalLock(t, time.Second)
				hold(t, cfg, slotsIn(order[0], 3))
				assert.Equal(t, WaitSameDir, refused(t, cfg, slotsIn(order[1], 3)).Reason)

				// The host itself says so too, when both asked at the same time.
				info, err := NewLockInfo("make test")
				require.NoError(t, err)
				_, result, err := background(connIn(home)).joinShared(cfg, info, resolvedDir(t, cfg, order[1]), 3, false, "")
				require.NoError(t, err)
				assert.Equal(t, joinSameDir, result)
			}
			after, err := os.ReadDir(home)
			require.NoError(t, err)
			assert.Len(t, after, len(before), "rr makes no directory to find that out")
		})
	}
}

// resolvedDir is dir as the host resolves it.
func resolvedDir(t *testing.T, cfg config.LockConfig, dir string) string {
	t.Helper()
	state, err := background(connIn(dir)).readHostState(cfg, dir, nil, true)
	require.NoError(t, err)
	return state.dir
}

// Names that this machine's disk takes for one have to be one for rr. It tries
// every character that Unicode says has another form.
func TestFoldName_GoesAsFarAsTheDisk(t *testing.T) {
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
			assert.Equal(t, foldName(first), foldName(name), "%+q and %+q", first, name)
		} else {
			firstOf[inode] = name
		}
	}
	assert.NotEmpty(t, firstOf)
}

// Two runs start on a host where a symlink points at a directory that isn't there
// yet, so only its text says where it leads.
func TestSameDir_ThroughASymlinkToNothing(t *testing.T) {
	home := homeWith(t)
	require.NoError(t, os.Symlink("real", filepath.Join(home, "alias")))
	cfg, _ := freeLocalLock(t, time.Second)
	hold(t, cfg, slotsIn("~/real", 3))
	assert.Equal(t, WaitSameDir, refused(t, cfg, slotsIn("~/alias/sub", 3)).Reason)
}
