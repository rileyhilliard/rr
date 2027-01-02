package lock

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
	rrerrors "github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
	sshtesting "github.com/rileyhilliard/rr/pkg/sshutil/testing"
)

// freeLocalLock returns the config of a local host's free lock and a
// connection to take it with.
func freeLocalLock(t *testing.T, timeout time.Duration) (config.LockConfig, *host.Connection) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("local client uses a POSIX shell")
	}
	cfg := config.LockConfig{
		Enabled: true,
		Timeout: timeout,
		Stale:   10 * time.Minute,
		Dir:     filepath.Join(t.TempDir(), "locks"),
	}
	return cfg, host.NewLocalHostConnection("dev", config.Host{Local: true})
}

// otherTicket puts another run's ticket, last refreshed age ago, ahead of
// any ticket a test takes, and returns its path.
func otherTicket(t *testing.T, cfg config.LockConfig, age time.Duration) string {
	t.Helper()
	require.NoError(t, os.MkdirAll(on(cfg).QueueDir(), 0o755))
	path := filepath.Join(on(cfg).QueueDir(), "1000000000-1-other")
	require.NoError(t, os.WriteFile(path, nil, 0o644))
	refreshed := time.Now().Add(-age)
	require.NoError(t, os.Chtimes(path, refreshed, refreshed))
	return path
}

func queued(t *testing.T, cfg config.LockConfig) []string {
	t.Helper()
	entries, err := os.ReadDir(on(cfg).QueueDir())
	require.NoError(t, err)
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// When the lock frees, the run that joined first gets it, whichever run
// tries first, and the next one gets it after that.
func TestTryAcquire_TicketsGoInOrder(t *testing.T) {
	cfg, conn := freeLocalLock(t, time.Second)
	first := JoinQueue(t.Context(), conn, cfg, "go test ./...")
	require.NotEmpty(t, first.name)
	second := JoinQueue(t.Context(), conn, cfg, "go test ./...")
	for second.name < first.name { // same second, sorted the other way
		second.Leave(t.Context())
		second = JoinQueue(t.Context(), conn, cfg, "go test ./...")
	}

	_, err := TryAcquire(conn, cfg, "second", WithTicket(second))
	require.ErrorIs(t, err, ErrLocked, "the first run is ahead")

	held, err := TryAcquire(conn, cfg, "first", WithTicket(first))
	require.NoError(t, err)
	first.Leave(t.Context())
	_, err = TryAcquire(conn, cfg, "second", WithTicket(second))
	require.ErrorIs(t, err, ErrLocked, "the first run holds it")

	require.NoError(t, held.Release())
	held, err = TryAcquire(conn, cfg, "second", WithTicket(second))
	require.NoError(t, err)
	require.NoError(t, held.Release())
}

// A run that just arrived doesn't take a free lock from under a waiting one.
func TestTryAcquire_NewRunYieldsToQueue(t *testing.T) {
	cfg, conn := freeLocalLock(t, time.Second)
	otherTicket(t, cfg, 0)

	_, err := TryAcquire(conn, cfg, "new run")
	require.ErrorIs(t, err, ErrLocked)
	assert.False(t, IsLocked(conn, cfg))
}

// A ticket nobody refreshes belongs to a run that was killed. It's dropped
// instead of blocking everyone behind it, also when the host's clock was set
// back since and the ticket looks new.
func TestTryAcquire_DeadTicketIsDropped(t *testing.T) {
	for name, age := range map[string]time.Duration{
		"expired":         ticketTTL + 10*time.Second,
		"from the future": -time.Hour,
	} {
		t.Run(name, func(t *testing.T) {
			cfg, conn := freeLocalLock(t, time.Second)
			otherTicket(t, cfg, age)

			held, err := TryAcquire(conn, cfg, "new run")
			require.NoError(t, err)
			require.NoError(t, held.Release())
			assert.Empty(t, queued(t, cfg))
		})
	}
}

// Acquire waits its turn even while the lock is free, and takes it once the
// run ahead leaves. Its own ticket is gone afterwards.
func TestAcquire_WaitsForRunAhead(t *testing.T) {
	cfg, conn := freeLocalLock(t, 10*time.Second)
	defer SetRetryIntervalForTesting(20 * time.Millisecond)()
	ahead := otherTicket(t, cfg, 0)

	held, err := Acquire(conn, cfg, "make test", WithWaitFunc(func(Wait) {
		assert.False(t, IsLocked(conn, cfg), "the lock is free; the queue is the wait")
		assert.Len(t, queued(t, cfg), 2)
		require.NoError(t, os.Remove(ahead))
	}))
	require.NoError(t, err)
	require.NoError(t, held.Release())
	assert.Empty(t, queued(t, cfg))
}

// A wait that ends without the lock gives up its place, so the runs behind
// it don't wait for its ticket to expire.
func TestAcquire_LeavesQueueWhenItGivesUp(t *testing.T) {
	defer SetRetryIntervalForTesting(20 * time.Millisecond)()

	t.Run("timeout", func(t *testing.T) {
		cfg, conn := heldLocalLock(t, 200*time.Millisecond)
		_, err := Acquire(conn, cfg, "make test")
		require.True(t, rrerrors.IsCode(err, rrerrors.ErrLock), "got %v", err)
		assert.Empty(t, queued(t, cfg))
	})

	t.Run("cancelled", func(t *testing.T) {
		cfg, conn := heldLocalLock(t, 10*time.Second)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		_, err := Acquire(conn, cfg, "make test", WithContext(ctx), WithWaitFunc(func(Wait) {
			assert.Len(t, queued(t, cfg), 1)
			cancel()
		}))
		require.True(t, rrerrors.IsCode(err, rrerrors.ErrInterrupted), "got %v", err)
		assert.Empty(t, queued(t, cfg))
	})
}

// Where the queue dir can't be made, a waiting run still gets the lock when
// it frees; it just has no place in line.
func TestAcquire_WorksWithoutAQueue(t *testing.T) {
	cfg, conn := freeLocalLock(t, 10*time.Second)
	defer SetRetryIntervalForTesting(20 * time.Millisecond)()
	other, err := TryAcquire(conn, cfg, "other run")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(on(cfg).QueueDir(), nil, 0o644), "a file where the dir goes")

	held, err := Acquire(conn, cfg, "make test", WithWaitFunc(func(Wait) {
		require.NoError(t, other.Release())
	}))
	require.NoError(t, err)
	require.NoError(t, held.Release())
}

// joinsLine reports whether cmd is the one that writes a new ticket.
func joinsLine(cmd string) bool { return sshtesting.LockCommand(cmd) == "join_queue" }

// A host can have a queue that this run can't write in, another user's for
// example. Its run could never get to the front there, so it doesn't wait for
// those in line, and doesn't keep asking.
func TestTryAcquire_RefusedTicketDoesNotWaitForTheLine(t *testing.T) {
	cfg, _ := freeLocalLock(t, time.Second)
	otherTicket(t, cfg, 0)
	conn, client := scriptedConn(repoDir)
	asked := 0
	client.refuse = func(cmd string) bool {
		if !joinsLine(cmd) {
			return false
		}
		asked++
		return true
	}

	ticket := JoinQueue(t.Context(), conn, cfg, "make test")
	held, err := TryAcquire(conn, cfg, "make test", WithTicket(ticket))

	require.NoError(t, err)
	require.NoError(t, held.Release())
	assert.Equal(t, 1, asked)
}

// pollWith tries for the free lock with ticket, as a waiting run does on each
// poll, and gives it up again.
func pollWith(t *testing.T, conn *host.Connection, cfg config.LockConfig, ticket *Ticket) {
	t.Helper()
	held, err := TryAcquire(conn, cfg, "poll", WithTicket(ticket))
	require.NoError(t, err)
	require.NoError(t, held.Release())
}

// A run whose ticket expired while its machine slept gets its old place back
// on the next poll, ahead of runs that joined later, and still says who it
// is. The same goes for a ticket that lost its content, or its whole dir.
func TestTicket_LostOneIsRestored(t *testing.T) {
	tests := []struct {
		name string
		lose func(t *testing.T, path string)
	}{
		{"file removed", func(t *testing.T, path string) { require.NoError(t, os.Remove(path)) }},
		{"file emptied", func(t *testing.T, path string) { require.NoError(t, os.Truncate(path, 0)) }},
		{"queue dir removed", func(t *testing.T, path string) { require.NoError(t, os.RemoveAll(filepath.Dir(path))) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, conn := freeLocalLock(t, time.Second)
			ticket := JoinQueue(t.Context(), conn, cfg, `go test -run 'A|B' "$PKG" \n`)
			path := filepath.Join(on(cfg).QueueDir(), ticket.name)
			before, err := os.ReadFile(path)
			require.NoError(t, err)
			require.NotEmpty(t, before)

			tt.lose(t, path)
			pollWith(t, conn, cfg, ticket)

			after, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, string(before), string(after))
			assert.Equal(t, []string{ticket.name}, queued(t, cfg))
		})
	}
}

// Polling keeps a waiting run's ticket alive.
func TestTicket_PollingRefreshesIt(t *testing.T) {
	cfg, conn := freeLocalLock(t, time.Second)
	ticket := JoinQueue(t.Context(), conn, cfg, "make test")
	path := filepath.Join(on(cfg).QueueDir(), ticket.name)
	old := time.Now().Add(-ticketTTL + 5*time.Second)
	require.NoError(t, os.Chtimes(path, old, old))

	pollWith(t, conn, cfg, ticket)

	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.WithinDuration(t, time.Now(), info.ModTime(), 5*time.Second)
}

const (
	repoDir  = "/srv/rr/repo"
	otherDir = "/srv/rr/other"
	thirdDir = "/srv/rr/third"
)

// connIn is a connection to this machine, as a host that's synced to, for a run
// that works in dir.
func connIn(dir string) *host.Connection {
	return host.NewLocalHostConnection("dev", config.Host{Dir: dir})
}

// writeTicket puts a live ticket with this name in the queue.
func writeTicket(t *testing.T, cfg config.LockConfig, name, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(on(cfg).QueueDir(), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(on(cfg).QueueDir(), name), []byte(content), 0o644))
}

// The name and content are what other rr versions and rr ps read, so they're
// spelled out here instead of built with the code under test.
func TestJoinQueue_TicketSaysWhoWaitsAndWhere(t *testing.T) {
	cfg, _ := freeLocalLock(t, time.Second)
	started := time.Now()
	ticket := JoinQueue(t.Context(), connIn(repoDir+"/"), cfg, "rr test")

	// 644870f4 is printf /srv/rr/repo | shasum -a 256, cut to 8 digits.
	assert.Regexp(t, `^\d{10}-`+strconv.Itoa(os.Getpid())+`-[0-9a-f]{8}`+machineHash()+`-w644870f4$`, ticket.name)
	data, err := os.ReadFile(filepath.Join(on(cfg).QueueDir(), ticket.name))
	require.NoError(t, err)
	var content map[string]any
	require.NoError(t, json.Unmarshal(data, &content))
	since, err := time.Parse(time.RFC3339Nano, content["since"].(string))
	require.NoError(t, err)
	assert.WithinDuration(t, started, since, 5*time.Second)
	delete(content, "since")
	hostname, err := os.Hostname()
	require.NoError(t, err)
	assert.Equal(t, map[string]any{
		"user":     currentUser(),
		"hostname": hostname,
		"command":  "rr test",
		"dir":      "/srv/rr/repo",
		"real_dir": "/srv/rr/repo",
		"pid":      float64(os.Getpid()),
	}, content)
}

func TestRunDir(t *testing.T) {
	project := t.TempDir()
	t.Chdir(project)
	wd, err := os.Getwd()
	require.NoError(t, err)
	t.Setenv("USER", "sam")

	tests := []struct {
		name string
		host config.Host
		want string
	}{
		{"remote dir is expanded", config.Host{Dir: "${HOME}/rr/${USER}"}, "~/rr/sam"},
		{"trailing slash is dropped", config.Host{Dir: "~/rr/repo/"}, "~/rr/repo"},
		{"root stays root", config.Host{Dir: "/"}, "/"},
		{"remote without a dir", config.Host{}, ""},
		{"local host's project dir", config.Host{Local: true, Dir: repoDir}, repoDir},
		{"local host without a dir", config.Host{Local: true}, wd},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, runDir(&host.Connection{Host: tt.host}))
		})
	}
}

// Whose turn it is, for a run in repoDir that finds the lock free. Tickets
// are named by who holds them; the run's own, when it has one, is always
// 1000000005.
func TestTryAcquire_Turns(t *testing.T) {
	const (
		repoWaits    = "-7-aaaaaaaa-w644870f4"
		repoResumes  = "-7-aaaaaaaa-r644870f4"
		otherWaits   = "-8-bbbbbbbb-w045ad805"
		otherResumes = "-8-bbbbbbbb-r045ad805"
		olderRR      = "-9-cccccccc"
	)
	const (
		noTicket = iota
		waiting
		resuming
		ticketNotWritten
	)
	tests := []struct {
		name   string
		ticket int
		queue  []string
		waits  bool
	}{
		{"no ticket, empty queue", noTicket, nil, false},
		{"no ticket, someone waits", noTicket, []string{"1000000001" + otherWaits}, true},
		{"no ticket, someone resumes", noTicket, []string{"1000000009" + otherResumes}, true},
		{"no ticket, own directory resumes", noTicket, []string{"1000000009" + repoResumes}, true},
		{"no ticket, only garbage names", noTicket, []string{"notes.txt", "1-2", "-", "x-1-aaaaaaaa", "1000000001-x-a", "99999999999999999999-1-a", "a b$(c)'\""}, false},

		{"first in line", waiting, []string{"1000000006" + otherWaits, "1000000007" + olderRR}, false},
		{"behind another", waiting, []string{"1000000001" + otherWaits}, true},
		{"behind an older rr", waiting, []string{"1000000001" + olderRR}, true},
		{"behind an unknown suffix", waiting, []string{"1000000001-8-bbbbbbbb-z9"}, true},
		{"behind one resuming elsewhere", waiting, []string{"1000000001" + otherResumes}, true},
		{"held back by a run ahead", waiting, []string{"1000000001" + repoResumes}, true},
		{"held back by a run behind", waiting, []string{"1000000009" + repoResumes}, true},
		{"behind one that's held back", waiting, []string{"1000000001" + otherWaits, "1000000009" + otherResumes}, false},

		{"resuming first in line", resuming, []string{"1000000006" + otherWaits}, false},
		{"resuming behind another", resuming, []string{"1000000001" + otherWaits}, true},
		{"resuming behind its own directory", resuming, []string{"1000000001" + repoWaits}, false},
		// The older rr waits for the held-back run ahead of it, which waits
		// for us. Waiting for either would hang all three.
		{"resuming behind an older rr that's stuck", resuming, []string{"1000000001" + repoWaits, "1000000002" + olderRR}, false},
		{"resuming behind an older rr that can go", resuming, []string{"1000000001" + olderRR, "1000000002" + repoWaits}, true},

		{"ticket not written", ticketNotWritten, []string{"1000000001" + otherWaits}, false},
		{"ticket not written, own directory resumes", ticketNotWritten, []string{"1000000009" + repoResumes}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, _ := freeLocalLock(t, time.Second)
			conn, client := scriptedConn(repoDir)
			tried := false
			client.before = func(cmd string) { tried = tried || sshtesting.LockCommand(cmd) == "claim" }
			for _, name := range tt.queue {
				writeTicket(t, cfg, name, "not json")
			}
			var ticket *Ticket
			switch tt.ticket {
			case waiting:
				ticket = &Ticket{conn: conn, host: on(cfg), name: "1000000005-5-dddddddd-w644870f4", content: "{}"}
			case resuming:
				ticket = &Ticket{conn: conn, host: on(cfg), name: "1000000005-5-dddddddd-r644870f4", content: "{}"}
			case ticketNotWritten:
				ticket = &Ticket{conn: conn, host: on(cfg)}
			}

			held, err := TryAcquire(conn, cfg, "rr test", WithTicket(ticket))
			if tt.waits {
				require.ErrorIs(t, err, ErrLocked)
				assert.False(t, tried, "it doesn't even take the lock for a moment, which could cost the next run a poll")
				assert.NoDirExists(t, LockDir(cfg))
				return
			}
			require.NoError(t, err)
			require.NoError(t, held.Release())
		})
	}
}

// A holder can yield between a waiting run's look at the queue and its mkdir.
// The run then finds the lock free, but gives it back, because a run of its
// directory is coming back to the host.
func TestTryAcquire_GivesTheLockBackWhenItsDirectoryResumes(t *testing.T) {
	for _, tt := range []struct {
		name    string
		resumes string
		wantErr error
	}{
		{"same directory", "1000000009-7-aaaaaaaa-r644870f4", ErrLocked},
		{"another directory", "1000000009-8-bbbbbbbb-r045ad805", nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg, _ := freeLocalLock(t, time.Second)
			conn, client := scriptedConn(repoDir)
			client.before = func(cmd string) {
				if sshtesting.LockCommand(cmd) == "claim" {
					writeTicket(t, cfg, tt.resumes, "{}")
				}
			}

			_, err := TryAcquire(conn, cfg, "rr test")
			require.ErrorIs(t, err, tt.wantErr)
			assert.Equal(t, tt.wantErr == nil, IsLocked(conn, cfg))
		})
	}
}

// If the lock can't be given back, the run doesn't go on as its holder: it
// would run in the directory of the run that's coming back.
// The removal can fail halfway. The lock then still names its holder, so it goes
// stale: without info.json it would block the host for good.
func TestTryAcquire_FailsWhenItCannotGiveTheLockBack(t *testing.T) {
	cfg, _ := freeLocalLock(t, time.Second)
	conn, client := scriptedConn(repoDir)
	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, "rm"), []byte("#!/bin/sh\nfor dir; do :; done\n/bin/rm -f \"$dir/info.json\"\necho 'rm: disk is on fire' >&2\nexit 1\n"), 0o755))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	client.before = func(cmd string) {
		if sshtesting.LockCommand(cmd) == "claim" {
			writeTicket(t, cfg, "1000000009-7-aaaaaaaa-r644870f4", "{}")
		}
	}

	held, err := TryAcquire(conn, cfg, "rr test")
	require.True(t, rrerrors.IsCode(err, rrerrors.ErrLockFailed), "got %v", err)
	require.NotErrorIs(t, err, ErrLocked)
	assert.Nil(t, held)
	assert.Contains(t, err.Error(), "rm: disk is on fire")
	assert.Equal(t, "rr test", holderCommand(conn, cfg))
}

// The holder says which directory it works in.
func TestLockInfo_Dir(t *testing.T) {
	cfg, _ := freeLocalLock(t, time.Second)
	conn := connIn(repoDir + "/")
	for name, acquire := range map[string]func() (*Lock, error){
		"Acquire":    func() (*Lock, error) { return Acquire(conn, cfg, "rr test") },
		"TryAcquire": func() (*Lock, error) { return TryAcquire(conn, cfg, "rr test") },
	} {
		t.Run(name, func(t *testing.T) {
			held, err := acquire()
			require.NoError(t, err)
			defer func() { require.NoError(t, held.Release()) }()
			data, err := os.ReadFile(filepath.Join(LockDir(cfg), "info.json"))
			require.NoError(t, err)
			assert.Contains(t, string(data), `"dir":"/srv/rr/repo"`)
		})
	}

	data, err := (&LockInfo{User: "sam", PID: 1}).Marshal()
	require.NoError(t, err)
	assert.NotContains(t, string(data), `"dir"`, "left out when unknown")
}

// queueScriptClient runs commands on this machine like a local host's client,
// in the shell a test picks, and lets the test act around each one.
type queueScriptClient struct {
	*host.LocalClient
	shell  string
	before func(cmd string)
	after  func(cmd string)
	kill   func(cmd string) bool // the host kills these before they do anything
	killed func(cmd string) bool // the host kills these once they have done everything
	refuse func(cmd string) bool // the command fails without running
	lost   bool                  // the connection is gone, so nothing runs
}

func (c *queueScriptClient) Exec(cmd string) (stdout, stderr []byte, exitCode int, err error) {
	if c.before != nil {
		c.before(cmd)
	}
	if c.after != nil {
		defer c.after(cmd)
	}
	if c.refuse != nil && c.refuse(cmd) {
		return nil, []byte("refused by the test"), 1, nil
	}
	if c.kill != nil && c.kill(cmd) {
		return nil, nil, 137, nil
	}
	if c.lost {
		return nil, nil, -1, errors.New("connection lost")
	}
	var outBuf, errBuf bytes.Buffer
	command := host.LocalCommand(context.Background(), c.shell, cmd)
	command.Stdout, command.Stderr = &outBuf, &errBuf
	runErr := command.Run()
	if c.killed != nil && c.killed(cmd) {
		return nil, nil, 137, nil
	}
	var exitErr *exec.ExitError
	if errors.As(runErr, &exitErr) {
		return outBuf.Bytes(), errBuf.Bytes(), exitErr.ExitCode(), nil
	}
	return outBuf.Bytes(), errBuf.Bytes(), 0, runErr
}

// scriptedConn is connIn with a client the test controls.
func scriptedConn(dir string) (*host.Connection, *queueScriptClient) {
	conn := connIn(dir)
	client := &queueScriptClient{LocalClient: host.NewLocalClient(), shell: "/bin/sh"}
	conn.Client = client
	return conn, client
}

// A host runs these commands in the user's login shell, so each has to work
// in all of them. Shells this machine doesn't have are left out; sh is always
// there.
func TestQueue_WorksInEveryShell(t *testing.T) {
	for _, name := range []string{"sh", "dash", "bash", "zsh"} {
		shell, err := exec.LookPath(name)
		if err != nil {
			t.Logf("no %s here", name)
			continue
		}
		t.Run(name, func(t *testing.T) {
			defer SetRetryIntervalForTesting(20 * time.Millisecond)()
			cfg, _ := freeLocalLock(t, 10*time.Second)
			repo, repoClient := scriptedConn(repoDir)
			other, otherClient := scriptedConn(otherDir)
			var complaints []string
			for _, client := range []*queueScriptClient{repoClient, otherClient} {
				client.shell = shell
			}
			writeTicket(t, cfg, "1000000000-1-aaaaaaaa", "")
			expired := time.Now().Add(-time.Minute)
			require.NoError(t, os.Chtimes(filepath.Join(on(cfg).QueueDir(), "1000000000-1-aaaaaaaa"), expired, expired))

			gate, err := Acquire(repo, cfg, `echo 'a\tb' "$HOME"`)
			require.NoError(t, err)
			assert.Empty(t, queued(t, cfg), "the expired ticket is gone")

			waiter := JoinQueue(t.Context(), other, cfg, `printf '%s\n' "it's"`)
			sameDir := JoinQueue(t.Context(), repo, cfg, "same directory")
			runs := waitingFor(t, repo, cfg)
			require.Len(t, runs, 2)
			assert.ElementsMatch(t, []string{`printf '%s\n' "it's"`, "same directory"}, []string{runs[0].Command, runs[1].Command})

			yielded, err := gate.Yield(context.Background(), cfg, WithWaitFunc(func(Wait) {
				_, err := TryAcquire(repo, cfg, "same directory", WithTicket(sameDir))
				if !errors.Is(err, ErrLocked) {
					complaints = append(complaints, "the same directory's run got in")
				}
				sameDir.Leave(t.Context())
				held, err := TryAcquire(other, cfg, "waiter", WithTicket(waiter))
				if err != nil {
					complaints = append(complaints, "the waiting run didn't get in: "+err.Error())
					return
				}
				waiter.Leave(t.Context())
				_ = held.Release()
			}))
			require.NoError(t, err)
			assert.True(t, yielded)
			assert.Empty(t, complaints)
			assert.True(t, IsLocked(repo, cfg))
			assert.Empty(t, queued(t, cfg))
			require.NoError(t, gate.Release())
		})
	}
}
