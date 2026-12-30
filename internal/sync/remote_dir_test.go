package sync

import (
	"bytes"
	stderrors "errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
	sshtesting "github.com/rileyhilliard/rr/pkg/sshutil/testing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests run the remote command in real shells on this machine. HOME is
// always a temp dir, and nothing here lets rsync get as far as a transfer.

// shellClient runs commands in a real shell the way sshd does: with HOME set
// and starting in startDir.
type shellClient struct {
	*sshtesting.MockClient
	shell    string // path of the login shell
	binDir   string // holds the "sh" the script runs in
	home     string
	startDir string
}

func (c *shellClient) Exec(cmd string) ([]byte, []byte, int, error) {
	var stdout, stderr bytes.Buffer
	run := exec.Command(c.shell, "-c", cmd)
	run.Dir = c.startDir
	run.Env = []string{"HOME=" + c.home, "PATH=" + c.binDir + ":/usr/bin:/bin"}
	run.Stdout, run.Stderr = &stdout, &stderr
	err := run.Run()
	var exitErr *exec.ExitError
	if stderrors.As(err, &exitErr) {
		return stdout.Bytes(), stderr.Bytes(), exitErr.ExitCode(), nil
	}
	return stdout.Bytes(), stderr.Bytes(), 0, err
}

// forEachShell runs test once per installed login shell. A POSIX shell is also
// used as the script's sh, so the script is checked in each one's dialect. A
// csh can't be, so it gets the system's sh.
func forEachShell(t *testing.T, test func(t *testing.T, shell, binDir string)) {
	t.Helper()
	for _, login := range []struct {
		name  string
		posix bool
	}{{"sh", true}, {"dash", true}, {"bash", true}, {"zsh", true}, {"csh", false}, {"tcsh", false}} {
		t.Run(login.name, func(t *testing.T) {
			shell, err := exec.LookPath(login.name)
			if err != nil {
				t.Skipf("%s not installed", login.name)
			}
			scriptShell := shell
			if !login.posix {
				scriptShell = "/bin/sh"
			}
			binDir := t.TempDir()
			require.NoError(t, os.Symlink(scriptShell, filepath.Join(binDir, "sh")))
			test(t, shell, binDir)
		})
	}
}

// remoteTree is a fake remote filesystem under a temp dir:
//
//	home/me/rr            the home directory is home/me
//	home/me2              a sibling whose name starts with the home's
//	work/deep             unrelated to home
//	links/home            -> home/me
//	links/homes           -> home
//	links/rr              -> home/me/rr
//	home/me/deep          -> work/deep
//	home/linked           -> work (a home reached through a symlink)
func remoteTree(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for _, dir := range []string{"home/me/rr", "home/me2", "work/deep", "links"} {
		require.NoError(t, os.MkdirAll(filepath.Join(root, dir), 0755))
	}
	for link, target := range map[string]string{
		"links/home":   "home/me",
		"links/homes":  "home",
		"links/rr":     "home/me/rr",
		"home/me/deep": "work/deep",
		"home/linked":  "work",
	} {
		require.NoError(t, os.Symlink(filepath.Join(root, target), filepath.Join(root, link)))
	}
	return root
}

func listTree(t *testing.T, root string) []string {
	t.Helper()
	var paths []string
	require.NoError(t, filepath.WalkDir(root, func(path string, _ fs.DirEntry, err error) error {
		paths = append(paths, path)
		return err
	}))
	return paths
}

// staleTime is older than any lockfile a test writes.
var staleTime = time.Unix(0, 0)

func shellConn(client *shellClient, dir string) *host.Connection {
	return &host.Connection{Name: "box", Alias: "box-lan", Client: client, Host: config.Host{Dir: dir}}
}

func requireRefused(t *testing.T, err error, dir string) {
	t.Helper()
	require.Error(t, err)
	require.True(t, errors.IsCode(err, errors.ErrConfig), "want a config error, got: %v", err)
	assert.Contains(t, err.Error(), "'box'")
	assert.Contains(t, err.Error(), "'"+dir+"'")
	assert.Contains(t, err.Error(), "deletes everything in it that isn't in the project")
	assert.Contains(t, err.Error(), "~/rr/${PROJECT}")
}

func TestEnsureRemoteDir_RefusesHomeAndItsParents(t *testing.T) {
	tests := []struct {
		name string
		dir  string // ROOT is replaced with the fake remote's root
		home string // under the root, home/me when empty
	}{
		{name: "tilde", dir: "~"},
		{name: "tilde slash", dir: "~/"},
		{name: "start directory", dir: "."},
		{name: "parent of start directory", dir: ".."},
		{name: "filesystem root", dir: "/"},
		{name: "filesystem root, two slashes", dir: "//"},
		{name: "absolute home", dir: "ROOT/home/me"},
		{name: "absolute home, extra slashes", dir: "/ROOT/home//me/"},
		{name: "parent of home", dir: "ROOT/home"},
		{name: "grandparent of home", dir: "ROOT"},
		{name: "symlink to home", dir: "ROOT/links/home"},
		{name: "symlink to parent of home", dir: "ROOT/links/homes"},
		{name: "dot dot back to home", dir: "~/rr/.."},
		{name: "dot dot after a symlink into home", dir: "ROOT/links/rr/.."},
		{name: "home is a symlink, dir is its target", dir: "ROOT/work", home: "home/linked"},
		{name: "home is a symlink, dir holds the symlink", dir: "ROOT/home", home: "home/linked"},
		{name: "home is a symlink, dir is its target's parent", dir: "ROOT/home", home: "links/home"},
		{name: "root when home doesn't exist", dir: "/", home: "home/gone"},
		{name: "parent of a home that doesn't exist", dir: "ROOT/home", home: "home/gone"},
	}

	forEachShell(t, func(t *testing.T, shell, binDir string) {
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				root := remoteTree(t)
				home := filepath.Join(root, "home", "me")
				client := &shellClient{shell: shell, binDir: binDir, home: home, startDir: home}
				if tt.home != "" {
					client.home = filepath.Join(root, tt.home)
				}
				dir := strings.ReplaceAll(tt.dir, "ROOT", root)
				before := listTree(t, root)

				err := ensureRemoteDir(shellConn(client, dir))

				requireRefused(t, err, dir)
				assert.Equal(t, before, listTree(t, root), "a refusal must not create anything")
			})
		}
	})
}

// Some rsync builds before 3.2.4 don't escape these characters, so rsync writes
// to the part of the path before the first one.
func TestEnsureRemoteDir_RefusesDirWhoseFirstPartIsHome(t *testing.T) {
	tests := []struct{ name, dir, refused string }{
		{name: "absolute home and a space", dir: "ROOT/home/me backup/app", refused: "ROOT/home/me"},
		{name: "parent of home and a space", dir: "ROOT/home old", refused: "ROOT/home"},
		{name: "absolute home and a separator", dir: "ROOT/home/me;x", refused: "ROOT/home/me"},
	}

	forEachShell(t, func(t *testing.T, shell, binDir string) {
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				root := remoteTree(t)
				home := filepath.Join(root, "home", "me")
				client := &shellClient{shell: shell, binDir: binDir, home: home, startDir: home}
				before := listTree(t, root)

				err := ensureRemoteDir(shellConn(client, strings.ReplaceAll(tt.dir, "ROOT", root)))

				requireRefused(t, err, strings.ReplaceAll(tt.refused, "ROOT", root))
				assert.Contains(t, err.Error(), strings.ReplaceAll(tt.dir, "ROOT", root), "the dir as the user wrote it")
				assert.Equal(t, before, listTree(t, root), "a refusal must not create anything")
			})
		}
	})
}

func TestEnsureRemoteDir_CreatesOtherDirs(t *testing.T) {
	tests := []struct {
		name string
		dir  string
		home string // absolute, or under the root; home/me when empty
		want string // directory that must exist afterwards, under the root
	}{
		{name: "new dir below home", dir: "~/rr/app", want: "home/me/rr/app"},
		{name: "existing dir below home", dir: "~/rr", want: "home/me/rr"},
		{name: "relative dir", dir: "projects/app", want: "home/me/projects/app"},
		{name: "spaces and quotes", dir: `~/rr/it's "my" app`, want: `home/me/rr/it's "my" app`},
		{name: "sibling whose name starts with the home's", dir: "ROOT/home/me2", want: "home/me2"},
		{name: "unrelated to home", dir: "ROOT/work/app", want: "work/app"},
		{name: "symlink to a dir below home", dir: "ROOT/links/rr", want: "home/me/rr"},
		{name: "dot dot after a symlink out of home", dir: "~/deep/..", want: "work"},
		{name: "home is the filesystem root", dir: "ROOT/work", home: "/", want: "work"},
		{name: "home doesn't exist", dir: "ROOT/work", home: "home/gone", want: "work"},
	}

	forEachShell(t, func(t *testing.T, shell, binDir string) {
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				root := remoteTree(t)
				home := filepath.Join(root, "home", "me")
				client := &shellClient{shell: shell, binDir: binDir, home: home, startDir: home}
				if tt.home != "" {
					client.home = tt.home
					if !filepath.IsAbs(tt.home) {
						client.home = filepath.Join(root, tt.home)
					}
				}

				err := ensureRemoteDir(shellConn(client, strings.ReplaceAll(tt.dir, "ROOT", root)))

				require.NoError(t, err)
				assert.DirExists(t, filepath.Join(root, tt.want))
			})
		}
	})
}

// The login shell knows its user's home even when HOME isn't set, so the
// script gets it as an argument. The fake sh drops HOME, which leaves the login
// shell with a temp dir to expand "~" to rather than this machine's real home.
func TestEnsureRemoteDir_RefusesHomeWithoutHOMEInScript(t *testing.T) {
	forEachShell(t, func(t *testing.T, shell, binDir string) {
		sh := filepath.Join(binDir, "sh")
		scriptShell, err := os.Readlink(sh)
		require.NoError(t, err)
		require.NoError(t, os.Remove(sh))
		require.NoError(t, os.Symlink(scriptShell, filepath.Join(binDir, "script-sh")))
		wrapper := "#!/bin/sh\nunset HOME\nexec script-sh \"$@\"\n"
		require.NoError(t, os.WriteFile(sh, []byte(wrapper), 0755))

		for _, dir := range []string{"~", ".", ".."} {
			t.Run(dir, func(t *testing.T) {
				home := filepath.Join(remoteTree(t), "home", "me")
				client := &shellClient{shell: shell, binDir: binDir, home: home, startDir: home}
				requireRefused(t, ensureRemoteDir(shellConn(client, dir)), dir)
			})
		}
	})
}

// rsync and rr's own commands read these paths differently, so nothing on the
// host can check them.
func TestEnsureRemoteDir_RefusesAmbiguousDirWithoutAskingHost(t *testing.T) {
	const (
		controlChar = "control character in its 'dir'"
		namedHome   = "Use ~/ for the login user's home directory, or an absolute path."
		expanded    = "has a wildcard, variable or command in it"
		outerSpace  = "has a space at the start or end of its 'dir'"
	)
	tests := []struct {
		name string
		dir  string
		want string
	}{
		{name: "tilde and newline", dir: "~\n", want: controlChar},
		{name: "start directory and newline", dir: ".\n", want: controlChar},
		{name: "absolute home and newline", dir: "/home/me\n", want: controlChar},
		{name: "carriage return inside a path", dir: "~/rr\r/app", want: controlChar},
		{name: "named home", dir: "~root", want: namedHome},
		{name: "named home with a domain", dir: "~me@corp.com", want: namedHome},
		{name: "path below a named home", dir: "~me/rr/app", want: namedHome},
		{name: "current directory shorthand", dir: "~+", want: namedHome},
		{name: "home variable with a suffix", dir: "${HOME}work", want: namedHome},
		{name: "leading space", dir: " ~", want: outerSpace},
		{name: "trailing space", dir: "~ ", want: outerSpace},
		{name: "wildcard", dir: "/home/m*", want: expanded},
		{name: "single-character wildcard", dir: "/home/m?", want: expanded},
		{name: "shell variable", dir: "$HOME", want: expanded},
		{name: "command substitution", dir: "`pwd`", want: expanded},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &statFakeClient{MockClient: sshtesting.NewMockClient("box")}
			conn := &host.Connection{Name: "box", Alias: "box-lan", Client: client, Host: config.Host{Dir: tt.dir}}

			err := ensureRemoteDir(conn)

			require.Error(t, err)
			assert.True(t, errors.IsCode(err, errors.ErrConfig), "want a config error, got: %v", err)
			assert.Contains(t, err.Error(), "'box'")
			assert.Contains(t, err.Error(), tt.want)
			assert.Empty(t, client.commands, "nothing may run on the host")
		})
	}
}

// This path leads nowhere until mkdir creates its missing part, and then it
// leads home, so a check that only runs before mkdir misses it.
func TestEnsureRemoteDir_RefusesDirThatBecomesHome(t *testing.T) {
	forEachShell(t, func(t *testing.T, shell, binDir string) {
		home := filepath.Join(remoteTree(t), "home", "me")
		client := &shellClient{shell: shell, binDir: binDir, home: home, startDir: home}

		requireRefused(t, ensureRemoteDir(shellConn(client, "~/new/..")), "~/new/..")
	})
}

// On a case-insensitive disk (macOS), another spelling of the home directory
// is still the home directory.
func TestEnsureRemoteDir_RefusesHomeInAnotherCase(t *testing.T) {
	root := remoteTree(t)
	home := filepath.Join(root, "home", "me")
	dir := filepath.Join(root, "HOME", "ME")
	if _, err := os.Stat(dir); err != nil {
		t.Skip("temp dir is on a case-sensitive filesystem")
	}
	forEachShell(t, func(t *testing.T, shell, binDir string) {
		client := &shellClient{shell: shell, binDir: binDir, home: home, startDir: home}
		requireRefused(t, ensureRemoteDir(shellConn(client, dir)), dir)
	})
}

func TestEnsureRemoteDir_ReportsMkdirFailure(t *testing.T) {
	forEachShell(t, func(t *testing.T, shell, binDir string) {
		home := filepath.Join(remoteTree(t), "home", "me")
		require.NoError(t, os.WriteFile(filepath.Join(home, "file"), nil, 0644))
		client := &shellClient{shell: shell, binDir: binDir, home: home, startDir: home}

		err := ensureRemoteDir(shellConn(client, "~/file/app"))

		require.Error(t, err)
		assert.True(t, errors.IsCode(err, errors.ErrSync))
		assert.Contains(t, err.Error(), "Couldn't create remote directory ~/file/app")
		assert.Contains(t, err.Error(), "Remote error: mkdir:")
	})
}

// Lockfile invalidation deletes remote directories, so the refusal has to
// come before it. The bogus rsync flag stops rsync if the refusal is lost.
func TestSyncWithOptions_RefusesHomeBeforeDeletingAnything(t *testing.T) {
	requireRsync(t)
	for name, dryRun := range map[string]bool{"sync": false, "dry run": true} {
		t.Run(name, func(t *testing.T) {
			root := remoteTree(t)
			home := filepath.Join(root, "home", "me")
			require.NoError(t, os.Mkdir(filepath.Join(home, "node_modules"), 0755))
			require.NoError(t, os.Chtimes(filepath.Join(home, "node_modules"), staleTime, staleTime))
			localDir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(localDir, "bun.lock"), nil, 0644))
			before := listTree(t, root)

			var invalidated []string
			client := &shellClient{shell: "/bin/sh", binDir: "/bin", home: home, startDir: home}
			err := SyncWithOptions(t.Context(), shellConn(client, "~"), localDir, badRsyncFlagCfg(), nil, &SyncOptions{
				DryRun:      dryRun,
				Invalidated: func(dir, _ string) { invalidated = append(invalidated, dir) },
			})

			requireRefused(t, err, "~")
			assert.Empty(t, invalidated)
			assert.Equal(t, before, listTree(t, root))
		})
	}
}
