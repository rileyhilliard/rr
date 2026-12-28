package sync

import (
	"errors"
	"io/fs"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// fakeTree is a local disk for the rules: the paths that exist, and the odd
// answers some of them give.
type fakeTree struct {
	paths     map[string]bool   // existing files and directories
	links     map[string]string // symlinks that resolve; a target of "" dangles
	empty     map[string]bool   // directories with nothing in them
	errs      map[string]error  // paths whose existence can't be checked
	emptyErrs map[string]error  // directories that can't be listed
	rejects   map[string]bool   // sources whose config turns pruning off
}

func (f fakeTree) exists(path string) (bool, error) {
	if err := f.errs[path]; err != nil {
		return false, err
	}
	_, isLink := f.links[path]
	return path == "/" || f.paths[path] || isLink, nil
}

func (f fakeTree) resolve(path string) (string, error) {
	target, isLink := f.links[path]
	if isLink && target == "" {
		return "", fs.ErrNotExist
	}
	if isLink {
		return target, nil
	}
	return path, nil
}

func (f fakeTree) isEmptyDir(path string) (bool, error) { return f.empty[path], f.emptyErrs[path] }

func (f fakeTree) allowsPrune(source string) bool { return !f.rejects[source] }

// ruleCase is one directory and what this machine knows. newRuleCase starts it
// as a directory every rule leaves alone; each test changes what it's about.
type ruleCase struct {
	dir   syncedDir
	rules cleanupRules
	tree  fakeTree
}

var (
	testNow  = time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	allowed  = true
	rejected = false
)

const testSource = "/Users/me/code/app"

func newRuleCase() *ruleCase {
	return &ruleCase{
		dir: syncedDir{name: "app", marker: &SourceMarker{
			SourcePath: testSource,
			Hostname:   "my-laptop",
			MachineID:  "id-mine",
			SyncedAt:   testNow.Add(-2 * time.Hour),
			RemoteDir:  "app",
			AutoPrune:  &allowed,
		}},
		rules: cleanupRules{
			currentDir:    "myapp@current",
			project:       "myapp",
			liveWorktrees: map[string]bool{"myapp": true, "current": true, "live": true},
			self:          machine{Hostname: "my-laptop", ID: "id-mine", OS: "linux"},
			now:           testNow,
			idleAfter:     14 * 24 * time.Hour,
		},
		tree: fakeTree{paths: map[string]bool{
			testSource: true, "/Users/me/code": true, "/Users/me": true, "/Users": true,
		}},
	}
}

func (c *ruleCase) sourceGone() { delete(c.tree.paths, testSource) }
func (c *ruleCase) idle()       { c.dir.marker.SyncedAt = testNow.Add(-15 * 24 * time.Hour) }

// rename makes dir the directory a sync wrote to under that name.
func (c *ruleCase) rename(name string) { c.dir.name, c.dir.marker.RemoteDir = name, name }

func (c *ruleCase) worktreeGone() {
	c.rename("myapp@gone")
	c.dir.marker.Worktree = "gone"
	c.moveSource("/Users/me/code/gone")
	c.dir.marker.SyncedAt = testNow // so no other rule applies
}

// sharedDir makes dir the main checkout's directory, last synced from a
// worktree that uses it too (worktree_isolation: false).
func (c *ruleCase) sharedDir() { c.dir.marker.Worktree = "feature" }

// moveSource changes the directory's source path to one that doesn't exist.
func (c *ruleCase) moveSource(path string) { c.dir.marker.SourcePath = path }

// oldMarker leaves out what an rr from before automatic cleanup didn't write.
func (c *ruleCase) oldMarker() { c.dir.marker.AutoPrune, c.dir.marker.RemoteDir = nil, "" }

const kept = PruneReason("")

type ruleTest struct {
	name  string
	setup func(c *ruleCase)
	want  PruneReason
}

func runRuleTests(t *testing.T, tests []ruleTest) {
	t.Helper()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newRuleCase()
			tt.setup(c)
			c.rules.local = c.tree
			reason, ok := c.rules.garbageReason(c.dir)
			assert.Equal(t, tt.want, reason)
			assert.Equal(t, tt.want != kept, ok)
		})
	}
}

func TestCleanup_WorktreeGone(t *testing.T) {
	runRuleTests(t, []ruleTest{
		{"git doesn't list the worktree", func(c *ruleCase) { c.worktreeGone() }, PruneWorktreeGone},
		{"no marker: an rr that predates them synced it", func(c *ruleCase) {
			c.worktreeGone()
			c.dir.marker = nil
		}, PruneWorktreeGone},
		{"a marker from this machine under an old hostname", func(c *ruleCase) {
			c.worktreeGone()
			c.dir.marker.Hostname = "my-laptop.lan"
		}, PruneWorktreeGone},
		{"no IDs, same hostname", func(c *ruleCase) {
			c.worktreeGone()
			c.dir.marker.MachineID = ""
		}, PruneWorktreeGone},
		{"a live worktree of another clone of the repo", func(c *ruleCase) {
			c.worktreeGone()
			c.tree.paths["/Users/me/code/gone"] = true
		}, kept},
		{"the disk can't say whether the worktree is there", func(c *ruleCase) {
			c.worktreeGone()
			c.tree.errs = map[string]error{"/Users/me/code/gone": fs.ErrPermission}
		}, kept},
		{"the last worktree in a folder of them", func(c *ruleCase) {
			c.worktreeGone()
			c.tree.empty = map[string]bool{"/Users/me/code": true}
		}, PruneWorktreeGone},
		{"a copy made on the host", func(c *ruleCase) {
			c.worktreeGone()
			c.dir.name = "myapp@gone-backup"
			c.rules.requested = true
		}, kept},
		{"another clone syncs there too", func(c *ruleCase) {
			c.worktreeGone()
			c.dir.marker.Shared = true
		}, kept},
		{"a worktree on a disk that isn't attached", func(c *ruleCase) {
			c.worktreeGone()
			c.moveSource("/Volumes/Ext/gone")
			c.tree.paths["/Volumes"] = true
		}, kept},
		{"a marker without a source path", func(c *ruleCase) {
			c.worktreeGone()
			c.moveSource("")
		}, kept},
		{"a relative source path, as an older rr could write", func(c *ruleCase) {
			c.worktreeGone()
			c.moveSource(".")
		}, kept},
		{"a live worktree", func(c *ruleCase) { c.worktreeGone(); c.rename("myapp@live") }, kept},
		{"another machine's worktree", func(c *ruleCase) {
			c.worktreeGone()
			c.dir.marker.MachineID = "id-theirs"
		}, kept},
		{"no IDs, another hostname", func(c *ruleCase) {
			c.worktreeGone()
			c.dir.marker.MachineID, c.dir.marker.Hostname = "", "their-laptop"
		}, kept},
		{"git couldn't list the worktrees", func(c *ruleCase) {
			c.worktreeGone()
			c.rules.liveWorktrees = nil
		}, kept},
		{"a suffix rr can't have written", func(c *ruleCase) { c.worktreeGone(); c.rename("myapp@we ird$name") }, kept},
		{"another project's worktree", func(c *ruleCase) { c.worktreeGone(); c.rename("other@gone") }, kept},
		{"the project turned pruning off when it synced", func(c *ruleCase) {
			c.worktreeGone()
			c.dir.marker.AutoPrune = &rejected
		}, kept},
		{"pruning turned off, but the user ran rr prune", func(c *ruleCase) {
			c.worktreeGone()
			c.dir.marker.AutoPrune = &rejected
			c.rules.requested = true
		}, PruneWorktreeGone},
	})
}

func TestCleanup_SourceGone(t *testing.T) {
	gone := func(change func(c *ruleCase)) func(c *ruleCase) {
		return func(c *ruleCase) {
			c.sourceGone()
			change(c)
		}
	}
	runRuleTests(t, []ruleTest{
		{"the source was deleted", gone(func(*ruleCase) {}), PruneSourceGone},
		{"its parents were deleted too", gone(func(c *ruleCase) {
			delete(c.tree.paths, "/Users/me/code")
		}), PruneSourceGone},
		{"with idle pruning off", gone(func(c *ruleCase) { c.rules.idleAfter = 0 }), PruneSourceGone},
		{"the source is still there", func(*ruleCase) {}, kept},
		{"a copy made on the host", gone(func(c *ruleCase) {
			c.dir.name = "app-experiment"
			c.rules.requested = true
		}), kept},
		{"shared by worktrees, and the last one synced is gone", gone(func(c *ruleCase) {
			c.sharedDir()
			c.rules.requested = true
		}), kept},
		{"shared by worktrees, and nobody synced it for longer than the limit", gone(func(c *ruleCase) {
			c.sharedDir()
			c.idle()
		}), PruneSourceGone},
		{"shared by worktrees, unused for long, with idle pruning off", gone(func(c *ruleCase) {
			c.sharedDir()
			c.idle()
			c.rules.idleAfter = 0
			c.rules.requested = true
		}), kept},
		{"another checkout or machine syncs there too", gone(func(c *ruleCase) {
			c.dir.marker.Shared = true
			c.rules.requested = true
		}), kept},
		{"shared with another checkout, and unused for longer than the limit", gone(func(c *ruleCase) {
			c.dir.marker.Shared = true
			c.idle()
		}), PruneSourceGone},
		{"a run without a sync used it a moment ago", gone(func(c *ruleCase) {
			c.dir.marker.UsedAt = testNow.Add(-time.Minute)
		}), kept},
		{"a worktree's own directory doesn't wait for the limit", gone(func(c *ruleCase) {
			c.sharedDir()
			c.rename("other@feature")
		}), PruneSourceGone},
		{"the disk can't say", gone(func(c *ruleCase) {
			c.tree.errs = map[string]error{testSource: fs.ErrPermission}
		}), kept},
		{"synced exactly an hour ago", gone(func(c *ruleCase) {
			c.dir.marker.SyncedAt = testNow.Add(-time.Hour)
		}), kept},
		{"the project turned pruning off, even for rr prune", gone(func(c *ruleCase) {
			c.dir.marker.AutoPrune = &rejected
			c.rules.requested = true
		}), kept},
		{"an older rr synced it", gone((*ruleCase).oldMarker), kept},
		{"an older rr synced it, and the user ran rr prune", gone(func(c *ruleCase) {
			c.oldMarker()
			c.rules.requested = true
		}), PruneSourceGone},
	})
}

// A missing path on a disk that isn't attached looks just like a deleted one.
func TestCleanup_SourceOnUnmountedDisk(t *testing.T) {
	missing := func(source string, change func(c *ruleCase)) func(c *ruleCase) {
		return func(c *ruleCase) {
			c.moveSource(source)
			for _, root := range []string{"/Volumes", "/mnt", "/media"} {
				c.tree.paths[root] = true
			}
			change(c)
		}
	}
	runRuleTests(t, []ruleTest{
		{"nothing of the path is left", missing("/data/app", func(*ruleCase) {}), kept},
		{"/Volumes without the disk", missing("/Volumes/Ext/app", func(*ruleCase) {}), kept},
		{"/mnt with an empty mount point", missing("/mnt/ext/app", func(c *ruleCase) {
			c.tree.paths["/mnt/ext"] = true
			c.tree.empty = map[string]bool{"/mnt/ext": true}
		}), kept},
		{"/mnt with a mount point that can't be read", missing("/mnt/ext/app", func(c *ruleCase) {
			c.tree.paths["/mnt/ext"] = true
			c.tree.emptyErrs = map[string]error{"/mnt/ext": errors.New("input/output error")}
		}), kept},
		{"a user's /media directory with other disks in it", missing("/media/me/ext/app", func(c *ruleCase) {
			c.tree.paths["/media/me"] = true
		}), kept},
		{"a symlink to a disk that's gone", missing("/Users/me/ext/app", func(c *ruleCase) {
			c.tree.links = map[string]string{"/Users/me/ext": ""}
		}), kept},
		{"a symlink to an empty mount point", missing("/Users/me/ext/app", func(c *ruleCase) {
			c.tree.links = map[string]string{"/Users/me/ext": "/mnt/ext"}
			c.tree.empty = map[string]bool{"/mnt/ext": true}
		}), kept},
		{"deleted from a disk that is attached", missing("/Volumes/Ext/app", func(c *ruleCase) {
			c.tree.paths["/Volumes/Ext"] = true
		}), PruneSourceGone},
		{"a mount point somewhere else, or a folder whose only project was deleted", missing("/data/projects/app", func(c *ruleCase) {
			c.tree.paths["/data"] = true
			c.tree.empty = map[string]bool{"/data": true}
			c.rules.requested = true
		}), kept},
		{"the same folder, unused for longer than the limit", missing("/data/projects/app", func(c *ruleCase) {
			c.tree.paths["/data"] = true
			c.tree.empty = map[string]bool{"/data": true}
			c.idle()
		}), PruneSourceGone},
	})
}

func TestCleanup_Idle(t *testing.T) {
	idle := func(change func(c *ruleCase)) func(c *ruleCase) {
		return func(c *ruleCase) {
			c.idle()
			change(c)
		}
	}
	runRuleTests(t, []ruleTest{
		{"not synced for longer than the limit", idle(func(*ruleCase) {}), PruneIdle},
		{"a live worktree's directory", idle(func(c *ruleCase) { c.rename("myapp@live") }), PruneIdle},
		{"a copy made on the host", idle(func(c *ruleCase) {
			c.dir.name = "app-experiment"
			c.rules.requested = true
		}), kept},
		{"an older rr synced it", idle((*ruleCase).oldMarker), kept},
		{"an older rr synced it, and the user ran rr prune", idle(func(c *ruleCase) {
			c.oldMarker()
			c.rules.requested = true
		}), PruneIdle},
		{"not synced for long, but a run used it since", idle(func(c *ruleCase) {
			c.dir.marker.UsedAt = testNow.Add(-24 * time.Hour)
		}), kept},
		{"synced exactly the limit ago", func(c *ruleCase) {
			c.dir.marker.SyncedAt = testNow.Add(-c.rules.idleAfter)
		}, kept},
		{"idle pruning is off", idle(func(c *ruleCase) { c.rules.idleAfter = 0 }), kept},
		{"a negative limit is off too", idle(func(c *ruleCase) { c.rules.idleAfter = -time.Hour }), kept},
		{"the project turned pruning off when it synced", idle(func(c *ruleCase) {
			c.dir.marker.AutoPrune = &rejected
			c.rules.requested = true
		}), kept},
		{"the project turned pruning off since", idle(func(c *ruleCase) {
			c.tree.rejects = map[string]bool{testSource: true}
			c.rules.requested = true
		}), kept},
		{"the disk can't say whether the source is there", idle(func(c *ruleCase) {
			c.tree.errs = map[string]error{testSource: fs.ErrPermission}
		}), kept},
	})
}

// Whatever a marker says, it has to be this machine's and make sense.
func TestCleanup_MarkersThatProveNothing(t *testing.T) {
	broken := map[string]func(c *ruleCase){
		"another machine's marker":  func(c *ruleCase) { c.dir.marker.MachineID = "id-theirs" },
		"a container sharing an ID": func(c *ruleCase) { c.dir.marker.Hostname = "3f2a" },
		"a marker without an ID":    func(c *ruleCase) { c.dir.marker.MachineID = "" },
		"this machine has no ID":    func(c *ruleCase) { c.rules.self.ID = "" },
		"a sync in the future":      func(c *ruleCase) { c.dir.marker.SyncedAt = testNow.Add(time.Minute) },
		"no sync time":              func(c *ruleCase) { c.dir.marker.SyncedAt = time.Time{} },
		"an empty source path":      func(c *ruleCase) { c.moveSource("") },
		"a relative source path":    func(c *ruleCase) { c.moveSource("code/app") },
		"no marker":                 func(c *ruleCase) { c.dir.marker = nil },
		"a marker that isn't JSON":  func(c *ruleCase) { c.dir.marker, c.dir.markerBroken = nil, true },
	}
	var tests []ruleTest
	for name, breakMarker := range broken {
		for state, makeGarbage := range map[string]func(*ruleCase){
			"source gone": (*ruleCase).sourceGone,
			"idle":        (*ruleCase).idle,
		} {
			tests = append(tests, ruleTest{name + ", " + state, func(c *ruleCase) {
				makeGarbage(c)
				c.rules.requested = true
				breakMarker(c)
			}, kept})
		}
	}
	tests = append(tests, ruleTest{"a marker that isn't JSON, worktree gone", func(c *ruleCase) {
		c.worktreeGone()
		c.dir.marker, c.dir.markerBroken = nil, true
	}, kept})
	runRuleTests(t, tests)
}

func TestCleanup_NamesThatNeverGo(t *testing.T) {
	var tests []ruleTest
	for name, dirName := range map[string]string{
		"the current directory":                    "myapp@current",
		"the current directory in different case":  "MyApp@Current",
		"rr's own trash":                           ".rr-trash-501",
		"any other hidden directory with a marker": ".cache",
	} {
		tests = append(tests,
			ruleTest{name + ", source gone", func(c *ruleCase) { c.sourceGone(); c.rename(dirName) }, kept},
			ruleTest{name + ", idle", func(c *ruleCase) { c.idle(); c.rename(dirName) }, kept},
		)
	}
	tests = append(tests, ruleTest{"the current directory, not in git's list", func(c *ruleCase) {
		c.worktreeGone()
		c.rename("myapp@current")
		delete(c.rules.liveWorktrees, "current")
	}, kept})
	runRuleTests(t, tests)
}
