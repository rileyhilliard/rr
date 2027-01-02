package parallel

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/pkg/sshutil"
)

// A host that a run comes back to after it let go of the lock: what it synced and
// set up there counts for as long as nobody else synced to the directory.

// syncTo makes hosts sync as remote ones do, with an rsync that does nothing.
func (f *lockFleet) syncTo(names ...string) {
	f.t.Helper()
	bin := f.t.TempDir()
	require.NoError(f.t, os.WriteFile(filepath.Join(bin, "rsync"), []byte("#!/bin/sh\nexit 0\n"), 0o700))
	f.t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, name := range names {
		f.noSync[name] = true
	}
}

// readsMarker reports whether a command reads the sync marker. Writing it is
// another command, and a sync that can't do that fails.
func readsMarker(cmd string) bool {
	return strings.Contains(cmd, ".rr-source") && strings.Contains(cmd, "then cat ")
}

func TestHostReturn_SyncsAndSetsUpAgainOnlyAfterAnotherSync(t *testing.T) {
	var unreadable atomic.Bool
	meanwhile := []struct {
		name string
		do   func(t *testing.T, marker string)
		runs int // how often the run syncs and sets up
	}{
		{"nobody synced", func(*testing.T, string) {}, 1},
		{"another run synced", func(t *testing.T, marker string) {
			assert.NoError(t, os.WriteFile(marker, []byte("theirs"), 0o600))
		}, 2},
		{"the marker is gone", func(t *testing.T, marker string) { assert.NoError(t, os.Remove(marker)) }, 2},
		{"the marker can't be read", func(*testing.T, string) { unreadable.Store(true) }, 2},
	}
	// Each way runs subtask one, lets go of the host, and runs two. happens is
	// called in between.
	ways := []struct {
		name string
		run  func(t *testing.T, f *lockFleet, cfg Config, happens func()) *Result
	}{
		{"after other runs went first", func(t *testing.T, f *lockFleet, cfg Config, happens func()) *Result {
			one, startOther := f.firstTask("a", t.TempDir(), newJournal(t), happens)
			cfg.CheckTask = startOther
			result := f.run(t.Context(), cfg, []string{"a"}, one, TaskInfo{Name: "two", Command: "true"})
			assert.Equal(t, []string{"a"}, f.yields)
			return result
		}},
		{"from an exclusive subtask to a shared one", func(t *testing.T, f *lockFleet, cfg Config, happens func()) *Result {
			f.giveSlots("a", 3)
			cfg.AfterTask = func(_ context.Context, task TaskInfo, _ TaskResult) {
				if task.Name == "one" {
					happens()
				}
			}
			return f.run(t.Context(), cfg, []string{"a"}, TaskInfo{Name: "one", Command: "true", Exclusive: true}, TaskInfo{Name: "two", Command: "true"})
		}},
	}
	for _, way := range ways {
		for _, tt := range meanwhile {
			t.Run(way.name+"/"+tt.name, func(t *testing.T) {
				f := newLockFleet(t, time.Hour, "a")
				f.syncTo("a")
				unreadable.Store(false)
				f.refuse["a"] = func(cmd string) bool { return unreadable.Load() && readsMarker(cmd) }
				var counter syncCounter
				setups := newJournal(t)
				result := way.run(t, f, Config{SyncOptions: counter.options, Setup: setups.note("setup")}, func() {
					tt.do(t, filepath.Join(f.hosts["a"].Dir, ".rr-source"))
				})

				require.Equal(t, []string{"one@a", "two@a"}, ranOn(result))
				assert.Equal(t, map[string]int{"a": tt.runs}, counter.syncs)
				assert.Len(t, setups.words(t), tt.runs)
			})
		}
	}
}

// The host gets its lock again and then doesn't say whether anybody synced. It
// leaves the run, and its subtask goes to another one.
func TestHostReturn_NoAnswerHandsTheSubtaskOn(t *testing.T) {
	f := newLockFleet(t, time.Hour, "a", "b")
	f.giveSlots("a", 3)
	f.syncTo("a")
	oneRan := filepath.Join(t.TempDir(), "one")
	f.wrap["a"] = func(inner sshutil.SSHClient) sshutil.SSHClient {
		return &markerTimeoutClient{SSHClient: inner, synced: oneRan}
	}
	f.dialing["b"] = func() { f.until("a leaves", f.requeued("a")) }
	result := f.run(t.Context(), Config{}, []string{"a", "b"},
		TaskInfo{Name: "one", Command: "touch '" + oneRan + "'", AllowedHosts: []string{"a"}, Exclusive: true},
		TaskInfo{Name: "two", Command: "true"})

	assert.Equal(t, []string{"one@a", "two@b"}, ranOn(result))
	assert.Equal(t, NotAnswering, f.reasons["a"])
}
