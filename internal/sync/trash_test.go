package sync

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
	sshtesting "github.com/rileyhilliard/rr/pkg/sshutil/testing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// loginShellClient stands in for a host whose login shell is the given one: it runs
// commands for real on this machine, in the test's temp dir.
type loginShellClient struct {
	*sshtesting.MockClient
	shell string
	home  string
}

func (c *loginShellClient) Exec(cmd string) (stdout, stderr []byte, exitCode int, err error) {
	command := exec.Command(c.shell, "-c", cmd)
	command.Dir = c.home
	command.Env = append(os.Environ(), "HOME="+c.home)
	stdout, err = command.Output()
	if exitErr, ok := err.(*exec.ExitError); ok {
		return stdout, exitErr.Stderr, exitErr.ExitCode(), nil
	}
	return stdout, nil, 0, err
}

// fullDiskClient is a host that can create files but not write to them.
type fullDiskClient struct{ *loginShellClient }

func (c fullDiskClient) Exec(cmd string) (stdout, stderr []byte, exitCode int, err error) {
	return c.loginShellClient.Exec(strings.Replace(cmd, "sh -c '", "sh -c 'printf() { return 1; }; ", 1))
}

// shellHostConn connects to a loginShellClient host whose project directory is
// <temp dir>/rr/<project>, already created.
func shellHostConn(t *testing.T, shell, project string) *host.Connection {
	t.Helper()
	home := t.TempDir()
	dir := filepath.Join(home, "rr", project)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	return &host.Connection{
		Name:   "test-host",
		Client: &loginShellClient{MockClient: sshtesting.NewMockClient("test-host"), shell: shell, home: home},
		Host:   config.Host{Dir: dir},
	}
}

// forEachLoginShell runs fn once per shell installed here that a host's user
// may have as login shell.
func forEachLoginShell(t *testing.T, fn func(t *testing.T, shell string)) {
	t.Helper()
	ran := 0
	for _, shell := range []string{"sh", "bash", "dash", "zsh"} {
		if _, err := exec.LookPath(shell); err != nil {
			continue
		}
		ran++
		t.Run(shell, func(t *testing.T) { fn(t, shell) })
	}
	require.Positive(t, ran)
}

// trashName is the trash directory of the user running the tests.
func trashName() string { return fmt.Sprintf(".rr-trash-%d", os.Getuid()) }

// waitForEmptyTrash waits until the background delete has finished.
func waitForEmptyTrash(t *testing.T, parent string) {
	t.Helper()
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Empty(c, dirNames(c, filepath.Join(parent, trashName())))
	}, 20*time.Second, 20*time.Millisecond)
}

func dirNames(t assert.TestingT, dir string) []string {
	entries, err := os.ReadDir(dir)
	assert.NoError(t, err)
	names := []string{}
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

// makeTree creates dir with a file, and a subdirectory nothing can be deleted
// from until it's made writable, like a Go module cache.
func makeTree(t *testing.T, dir string) {
	t.Helper()
	locked := filepath.Join(dir, "cache", "locked")
	require.NoError(t, os.MkdirAll(locked, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(locked, "file"), []byte("x"), 0o444))
	require.NoError(t, os.Chmod(locked, 0o555))
	require.NoError(t, os.Chmod(filepath.Join(dir, "cache"), 0o555))
	require.NoError(t, os.Chmod(dir, 0o555))
	t.Cleanup(func() { _ = exec.Command("chmod", "-R", "u+rwx", dir).Run() })
}

// requireTrashed moves a directory to the trash, which has to work.
func requireTrashed(t *testing.T, conn *host.Connection, parent, currentDir, name string) {
	t.Helper()
	moved, err := moveToTrash(conn, parent, currentDir, syncedDir{name: name}, nil)
	require.NoError(t, err)
	require.True(t, moved)
}

func TestTrash_RemovesTheDirectoryAndNothingElse(t *testing.T) {
	forEachLoginShell(t, func(t *testing.T, shell string) {
		for _, name := range []string{"app", "my app", `it's "$HOME" *`, "-rf"} {
			t.Run(name, func(t *testing.T) {
				conn := shellHostConn(t, shell, "current")
				parent := filepath.Dir(conn.Host.Dir)
				makeTree(t, filepath.Join(parent, name))
				require.NoError(t, os.Mkdir(filepath.Join(parent, "sibling"), 0o755))

				requireTrashed(t, conn, parent, "current", name)
				assert.Equal(t, []string{trashName(), "current", "sibling"}, dirNames(t, parent))
				trashed := dirNames(t, filepath.Join(parent, trashName()))
				require.Len(t, trashed, 1)
				age := newTrashEntry(trashed[0], time.Now()).age
				assert.Less(t, age.Abs(), time.Minute, "%s should say when it was moved", trashed[0])

				require.NoError(t, emptyTrash(conn, parent))
				waitForEmptyTrash(t, parent)
				assert.Equal(t, []string{trashName(), "current", "sibling"}, dirNames(t, parent))
			})
		}
	})
}

func TestTrash_KeepsTheHomeDirectory(t *testing.T) {
	forEachLoginShell(t, func(t *testing.T, shell string) {
		users := t.TempDir()
		home := filepath.Join(users, "me", "nested")
		require.NoError(t, os.MkdirAll(home, 0o755))
		require.NoError(t, os.Mkdir(filepath.Join(users, "other"), 0o755))
		require.NoError(t, os.Symlink(home, filepath.Join(users, "link")))
		conn := &host.Connection{
			Name:   "test-host",
			Client: &loginShellClient{MockClient: sshtesting.NewMockClient("test-host"), shell: shell, home: home},
		}

		for parent, name := range map[string]string{users: "me", filepath.Join(users, "me"): "nested", users + "/": "link"} {
			_, err := moveToTrash(conn, parent, "current", syncedDir{name: name}, nil)
			require.ErrorContains(t, err, "home directory", "%s/%s", parent, name)
		}
		assert.DirExists(t, home)
		requireTrashed(t, conn, users, "current", "other")
	})
}

// pnpm, uv and bun hard-link files from a shared store, so changing a file's
// mode here would change it there.
func TestTrash_LeavesHardLinkedFilesAlone(t *testing.T) {
	conn := shellHostConn(t, "sh", "current")
	parent := filepath.Dir(conn.Host.Dir)
	stored := filepath.Join(t.TempDir(), "stored")
	require.NoError(t, os.WriteFile(stored, []byte("x"), 0o444))
	require.NoError(t, os.Mkdir(filepath.Join(parent, "app"), 0o755))
	require.NoError(t, os.Link(stored, filepath.Join(parent, "app", "linked")))

	requireTrashed(t, conn, parent, "current", "app")
	require.NoError(t, emptyTrash(conn, parent))
	waitForEmptyTrash(t, parent)

	info, err := os.Stat(stored)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o444), info.Mode().Perm())
}

func TestTrash_DoesNotFollowSymlinks(t *testing.T) {
	t.Run("inside a removed directory", func(t *testing.T) {
		conn := shellHostConn(t, "sh", "current")
		parent := filepath.Dir(conn.Host.Dir)
		outside := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(outside, "keep"), nil, 0o644))
		require.NoError(t, os.Mkdir(filepath.Join(parent, "app"), 0o755))
		require.NoError(t, os.Symlink(outside, filepath.Join(parent, "app", "link")))

		requireTrashed(t, conn, parent, "current", "app")
		require.NoError(t, emptyTrash(conn, parent))
		waitForEmptyTrash(t, parent)
		assert.Equal(t, []string{"keep"}, dirNames(t, outside))
	})

	t.Run("a trash that is one is refused", func(t *testing.T) {
		conn := shellHostConn(t, "sh", "current")
		parent := filepath.Dir(conn.Host.Dir)
		outside := t.TempDir()
		require.NoError(t, os.Symlink(outside, filepath.Join(parent, trashName())))
		require.NoError(t, os.Mkdir(filepath.Join(parent, "app"), 0o755))

		_, err := moveToTrash(conn, parent, "current", syncedDir{name: "app"}, nil)
		require.Error(t, err)
		assert.True(t, errors.IsCode(err, errors.ErrSync))
		assert.Contains(t, err.Error(), trashName()+" is a symlink")
		assert.DirExists(t, filepath.Join(parent, "app"))
		assert.Empty(t, dirNames(t, outside))
	})
}

// The delete has to outlive the SSH session that started it, and the session
// must not wait for it. A stand-in for rm holds the delete up until the test
// lets it go, and gets the hangup a closing session can send.
func TestTrash_DeletesInTheBackground(t *testing.T) {
	bin := t.TempDir()
	started, release := filepath.Join(bin, "started"), filepath.Join(bin, "release")
	// It gives up without deleting when nobody releases it.
	require.NoError(t, os.WriteFile(filepath.Join(bin, "rm"), fmt.Appendf(nil, `#!/bin/sh
echo $$ >%[1]q.tmp && mv %[1]q.tmp %[1]q
tries=0
while [ ! -e %[2]q ]; do
  tries=$((tries + 1))
  [ -d %[3]q ] && [ "$tries" -lt 600 ] || exit 1
  sleep 0.05
done
exec /bin/rm "$@"
`, started, release, bin), 0o755))
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	conn := shellHostConn(t, "sh", "current")
	parent := filepath.Dir(conn.Host.Dir)
	makeTree(t, filepath.Join(parent, "app"))
	requireTrashed(t, conn, parent, "current", "app")

	returned := make(chan error, 1)
	go func() { returned <- emptyTrash(conn, parent) }()
	select {
	case err := <-returned:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Error("emptyTrash waits for the delete to finish")
		require.NoError(t, os.WriteFile(release, nil, 0o644))
		<-returned
		return
	}
	assert.Len(t, dirNames(t, filepath.Join(parent, trashName())), 1, "still there when emptyTrash returns")

	var pid int
	require.Eventually(t, func() bool {
		text, err := os.ReadFile(started)
		if err != nil {
			return false
		}
		pid, err = strconv.Atoi(strings.TrimSpace(string(text)))
		return err == nil
	}, 10*time.Second, 10*time.Millisecond)
	hungUp, err := os.FindProcess(pid)
	require.NoError(t, err)
	require.NoError(t, hungUp.Signal(syscall.SIGHUP))

	require.NoError(t, os.WriteFile(release, nil, 0o644))
	waitForEmptyTrash(t, parent)
}

func TestTrash_RefusesAnythingButASibling(t *testing.T) {
	tests := []struct{ name, parent, dir string }{
		{"the current directory", "", "current"},
		{"the current directory in different case", "", "Current"},
		{"no name", "", ""},
		{"the parent itself", "", "."},
		{"above the parent", "", ".."},
		{"a hidden directory", "", ".ssh"},
		{"the trash", "", trashName()},
		{"a deeper path", "", "app/node_modules"},
		{"a path out of the parent", "", "app/../../x"},
		{"the filesystem root as parent", "/", "app"},
		{"a relative parent", ".", "app"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conn := shellHostConn(t, "sh", "current")
			siblings := filepath.Dir(conn.Host.Dir)
			require.NoError(t, os.MkdirAll(filepath.Join(siblings, "app", "node_modules"), 0o755))
			parent := tt.parent
			if parent == "" {
				parent = siblings
			}

			_, err := moveToTrash(conn, parent, "current", syncedDir{name: tt.dir}, nil)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "Refusing to remove")
			assert.Equal(t, []string{"app", "current"}, dirNames(t, siblings), "nothing moved")
		})
	}

	t.Run("no parent", func(t *testing.T) {
		conn := shellHostConn(t, "sh", "current")
		_, err := moveToTrash(conn, "", "current", syncedDir{name: "app"}, nil)
		require.ErrorContains(t, err, "Refusing to remove")
	})
}

func TestOverdueTrashError(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	entry := func(name string, age time.Duration) trashEntry {
		return newTrashEntry(fmt.Sprintf(".rr-trash-501/%s-%d.77", name, now.Add(-age).Unix()), now)
	}

	assert.NoError(t, overdueTrashError("~/rr", nil))
	assert.NoError(t, overdueTrashError("~/rr", []trashEntry{
		entry("fresh", time.Minute),
		entry("a-day", 24*time.Hour),
		newTrashEntry(".rr-trash-501/no-time-in-it", now),
	}))

	err := overdueTrashError("~/rr", []trashEntry{entry("my-app", 25*time.Hour), entry("fresh", time.Minute)})
	require.Error(t, err)
	assert.True(t, errors.IsCode(err, errors.ErrSync))
	assert.Contains(t, err.Error(), "~/rr/.rr-trash-501/my-app-1799910000.77")
	assert.NotContains(t, err.Error(), "fresh")
}
