//go:build !windows

package lock

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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

// macOS takes both spellings of é for one name. The first run of a project has no
// directory on the host yet, and still has to keep the other spelling out.
func TestSameDir_WhateverTheUnicodeSpelling(t *testing.T) {
	const composed, decomposed = "~/x/caf\u00e9", "~/x/cafe\u0301"
	home := homeWith(t)
	require.NoError(t, os.Mkdir(home+"/probe-\u00e9", 0o755))
	if _, err := os.Stat(home + "/probe-e\u0301"); err != nil {
		t.Skip("this disk takes them for two names")
	}
	cfg, _ := freeLocalLock(t, time.Second)
	hold(t, cfg, slotsIn(composed, 3))
	assert.Equal(t, WaitSameDir, refused(t, cfg, slotsIn(decomposed, 3)).Reason)
}
