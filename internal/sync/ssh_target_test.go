package sync

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/host"
)

// rsyncTransfer is the part of an rsync command line that decides which
// machine it reaches: the ssh command after -e, and the remote path.
type rsyncTransfer struct {
	sshCmd string
	remote string
}

// transfers returns the rsync transfers of a sync and of a pull of out.txt
// for a host whose ssh entry is entry and whose dir is ~/p.
func transfers(t *testing.T, entry string) map[string]rsyncTransfer {
	t.Helper()
	conn := &host.Connection{Name: "box", Alias: entry, Host: config.Host{Dir: "~/p"}}

	syncArgs, err := BuildArgs(conn, t.TempDir(), config.SyncConfig{})
	require.NoError(t, err)
	pullArgs, err := BuildPullArgs(conn, []string{"out.txt"}, ".", nil)
	require.NoError(t, err)

	return map[string]rsyncTransfer{
		"sync": {sshCmd: argAfter(t, syncArgs, "-e"), remote: syncArgs[len(syncArgs)-1]},
		"pull": {sshCmd: argAfter(t, pullArgs, "-e"), remote: strings.TrimSuffix(pullArgs[len(pullArgs)-2], "out.txt")},
	}
}

func argAfter(t *testing.T, args []string, flag string) string {
	t.Helper()
	for i, arg := range args[:len(args)-1] {
		if arg == flag {
			return args[i+1]
		}
	}
	require.Fail(t, "flag not found", "%s in %v", flag, args)
	return ""
}

var (
	portFlag    = regexp.MustCompile(` -p (\S+)`)
	controlPath = regexp.MustCompile(`ControlPath=(\S+)`)
)

// socketOf returns the ControlPath an ssh command uses.
func socketOf(t *testing.T, sshCmd string) string {
	t.Helper()
	match := controlPath.FindStringSubmatch(sshCmd)
	require.NotNil(t, match, "ControlPath in %s", sshCmd)
	return match[1]
}

// rsync ends a host at the first colon, so a port left in the entry would
// become part of the remote path.
func TestRsyncReachesTheHostInTheEntry(t *testing.T) {
	tests := []struct {
		entry      string
		wantRemote string
		wantPort   string // "" for no -p, which leaves the port to ~/.ssh/config
	}{
		{entry: "box", wantRemote: "box:~/p/"},
		{entry: "me@10.0.0.5", wantRemote: "me@10.0.0.5:~/p/"},
		{entry: "10.0.0.5:2222", wantRemote: "10.0.0.5:~/p/", wantPort: "2222"},
		{entry: "me@10.0.0.5:2222", wantRemote: "me@10.0.0.5:~/p/", wantPort: "2222"},
		{entry: "me@10.0.0.5:22", wantRemote: "me@10.0.0.5:~/p/", wantPort: "22"},
		{entry: "::1", wantRemote: "[::1]:~/p/"},
		{entry: "me@::1", wantRemote: "me@[::1]:~/p/"},
		{entry: "[::1]:2222", wantRemote: "[::1]:~/p/", wantPort: "2222"},
	}
	for _, tt := range tests {
		for command, got := range transfers(t, tt.entry) {
			t.Run(command+" "+tt.entry, func(t *testing.T) {
				assert.Equal(t, tt.wantRemote, got.remote)
				port := ""
				if match := portFlag.FindStringSubmatch(got.sshCmd); match != nil {
					port = match[1]
				}
				assert.Equal(t, tt.wantPort, port)
			})
		}
	}
}

// A socket shared by two destinations sends one's files to the other's
// machine (#288).
func TestControlSocketIsPerDestination(t *testing.T) {
	projectA, projectB := t.TempDir(), t.TempDir()

	t.Chdir(projectA)
	inA := transfers(t, "box")
	socket := socketOf(t, inA["sync"].sshCmd)

	assert.Contains(t, socket, "%C", "ssh's hash of the host, port, user and jump host")
	assert.Equal(t, inA["sync"].sshCmd, inA["pull"].sshCmd, "sync and pull reuse one connection")
	assert.Equal(t, inA, transfers(t, "box"), "a repeat run reuses the connection")
	assert.NotEqual(t, socket, socketOf(t, transfers(t, "box2")["sync"].sshCmd),
		"a ProxyCommand that differs between two entries isn't in %C")

	t.Chdir(projectB)
	assert.NotEqual(t, socket, socketOf(t, transfers(t, "box")["sync"].sshCmd),
		"a ProxyCommand can pick the machine from the working directory")
}

// rr sees the symlink's path as its working directory, which stays the same
// when the link is pointed at another project.
func TestControlSocketIsPerDestination_RepointedSymlink(t *testing.T) {
	projectA, projectB := t.TempDir(), t.TempDir()
	link := filepath.Join(t.TempDir(), "current")
	socketVia := func(project string) string {
		require.NoError(t, os.RemoveAll(link))
		require.NoError(t, os.Symlink(project, link))
		t.Chdir(link) // also sets PWD to the link
		workDir, err := os.Getwd()
		require.NoError(t, err)
		require.Equal(t, link, workDir)
		return socketOf(t, transfers(t, "box")["sync"].sshCmd)
	}

	viaA := socketVia(projectA)

	assert.NotEqual(t, viaA, socketVia(projectB))
	assert.Equal(t, viaA, socketVia(projectA), "the same project reuses its connection")

	t.Chdir(projectA)
	assert.NotEqual(t, viaA, socketOf(t, transfers(t, "box")["sync"].sshCmd),
		"a ProxyCommand can read PWD, which differs without the link")
}

// Without a working directory rr can't tell which project a socket is for.
func TestControlSocketNotSharedWithoutAWorkingDirectory(t *testing.T) {
	gone := filepath.Join(t.TempDir(), "gone")
	require.NoError(t, os.Mkdir(gone, 0o755))
	t.Chdir(gone)
	require.NoError(t, os.Remove(gone))

	sshCmd := transfers(t, "box")["sync"].sshCmd

	assert.Equal(t, "none", socketOf(t, sshCmd))
	assert.Contains(t, sshCmd, "ControlMaster=no")
}

// ssh appends a 17-character suffix to the socket path while creating it, and
// macOS allows 103 characters plus a terminating NUL.
func TestControlSocketFitsMacOSPathLimit(t *testing.T) {
	const (
		macOSMaxPath   = 103
		hashLength     = 40 // %C is a hex SHA-1
		suffixLength   = 17
		maxUIDLength   = 10 // 4294967295
		longDirSegment = "a-rather-long-directory-name-for-a-project"
	)
	dir := t.TempDir() + strings.Repeat("/"+longDirSegment, 4)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	t.Chdir(dir)

	socket := socketOf(t, transfers(t, "someone@"+strings.Repeat("long-name.", 10)+"example.com:2222")["sync"].sshCmd)

	expanded := strings.Replace(socket, "%C", strings.Repeat("0", hashLength), 1)
	uidPadding := maxUIDLength - len(fmt.Sprint(os.Getuid()))
	assert.LessOrEqual(t, len(expanded)+uidPadding+suffixLength, macOSMaxPath)
}
