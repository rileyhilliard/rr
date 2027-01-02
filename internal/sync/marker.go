package sync

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/util"
	"github.com/rileyhilliard/rr/pkg/sshutil"
)

// sourceMarkerFile is written to the remote sync root before and after every
// rsync, recording where the tree came from. The first write keeps other
// projects' cleanup away while rsync runs. rsync protects it via a filter rule
// in BuildArgs so --delete never removes it.
const sourceMarkerFile = ".rr-source"

// cloneIDFile holds the clone ID, inside the clone's git common dir.
const cloneIDFile = "rr-clone-id"

// SourceMarker records the provenance of a remote sync directory.
type SourceMarker struct {
	SourcePath string    `json:"source_path"`
	Hostname   string    `json:"hostname"`
	MachineID  string    `json:"machine_id,omitempty"`
	CloneID    string    `json:"clone_id,omitempty"`
	Branch     string    `json:"branch,omitempty"`
	Head       string    `json:"head,omitempty"`
	Worktree   string    `json:"worktree,omitempty"`
	SyncedAt   time.Time `json:"synced_at"`
	// RemoteDir is the name of the remote directory this sync wrote to. A copy
	// or a rename made on the host carries the marker along, but not the name.
	// Empty means an older rr wrote the marker.
	RemoteDir string `json:"remote_dir,omitempty"`
	// AutoPrune is the project's sync.prune_worktrees at the time of the sync:
	// whether rr may remove this directory once nothing needs it. Nil means an
	// rr from before the field wrote the marker, so the choice isn't known.
	AutoPrune *bool `json:"auto_prune,omitempty"`
	// Shared means that more than one checkout or machine syncs to this
	// directory. The rest of the marker describes only the last of them, so
	// what became of that one doesn't settle whether the directory is needed.
	Shared bool `json:"shared,omitempty"`
	// Mixed means that files of another tree may still be here: a sync that was
	// to replace them has started and not finished. See destination. Nil means that an
	// rr from before the field wrote the marker. It names its own tree even when it
	// took a file of another one for equal, so then they may be here too.
	Mixed *bool `json:"mixed,omitempty"`
	// UsedAt is when a run that didn't sync last used the directory. See MarkUsed.
	UsedAt time.Time `json:"used_at,omitzero"`
}

// lastUsed is when the directory was last synced to or run in.
func (s SourceMarker) lastUsed() time.Time {
	if s.UsedAt.After(s.SyncedAt) {
		return s.UsedAt
	}
	return s.SyncedAt
}

// SyncWarning is a non-fatal condition surfaced during sync.
type SyncWarning struct {
	Code    string                 // e.g. "source_mismatch"
	Message string                 // human-readable
	Details map[string]interface{} // structured payload for phase events
}

// SyncOptions carries optional sync behavior.
type SyncOptions struct {
	// DryRun previews the sync without changing the remote tree: rsync runs
	// with --dry-run, stale directories are reported through Invalidated but
	// not deleted, and the provenance marker and the prune pass are
	// skipped. The remote sync dir is still created if missing, since rsync
	// needs it to exist.
	DryRun bool
	// Invalidated is called for each stale remote directory removed by
	// lockfile invalidation before rsync runs (nil to ignore).
	Invalidated InvalidationNotifyFunc
	// Warn receives non-fatal warnings (nil to ignore).
	Warn func(SyncWarning)
	// Pruned receives each remote directory removed after a sync because
	// nothing needs it any more (nil to ignore).
	Pruned func(PrunedDir)
	// GuardRemoval is PruneOptions.GuardRemoval for the prune after the sync. It
	// comes from the host's lock. Nil means that this run doesn't have that, and
	// then there's no prune: another run may be using a directory that looks
	// unneeded (see Prune).
	GuardRemoval RemovalGuard
	// PruneIdleAfter is PruneOptions.IdleAfter for the prune after the sync.
	PruneIdleAfter time.Duration
}

// machine identifies the machine running rr, for comparing against markers.
type machine struct {
	Hostname string
	ID       string // util.MachineID(); "" when the platform has none
	OS       string // runtime.GOOS
	CloneID  string // the synced clone's ID; only set when ID is ""
}

// localMachine describes the machine running rr, syncing localDir.
func localMachine(localDir string) machine {
	hostname, _ := os.Hostname()
	return machineFor(hostname, util.MachineID(), localDir)
}

// machineFor describes a machine syncing localDir. Without a platform ID,
// as in most slim containers, the clone gets one: a recreated container
// usually has a new hostname, while the clone's volume stays.
func machineFor(hostname, platformID, localDir string) machine {
	m := machine{Hostname: hostname, ID: platformID, OS: runtime.GOOS}
	if platformID == "" {
		m.CloneID = cloneID(localDir)
	}
	return m
}

// cloneID returns the random ID of the git clone holding localDir, creating it
// on first use, or "" outside git or when it can't be saved. It's in the common
// dir because pruning judges a directory by the clone's worktree list, which
// every worktree of the clone shares and no other clone does.
func cloneID(localDir string) string {
	commonDir := config.GitCommonDir(localDir)
	if commonDir == "" {
		return ""
	}
	return util.SavedID(filepath.Join(commonDir, cloneIDFile))
}

// syncedBy reports whether the marker was written from machine m. The
// machine ID decides when both sides have one, since macOS renames the
// hostname per network. Without that, a matching clone ID is proof enough, and
// anything else (markers from older rr versions, another clone) falls back to
// the hostname.
func (s SourceMarker) syncedBy(m machine) bool {
	if s.MachineID != "" && m.ID != "" {
		return s.MachineID == m.ID
	}
	if s.CloneID != "" && s.CloneID == m.CloneID {
		return true
	}
	return s.Hostname == m.Hostname
}

// provablySyncedBy is the stricter form of syncedBy for deciding to delete
// something because of what this machine's disk looks like. Both machine IDs
// have to be known and equal. Containers can share the ID of their host or
// image, so the hostname has to match too, except on macOS: there the hostname
// changes with the network and the ID belongs to the hardware.
func (s SourceMarker) provablySyncedBy(m machine) bool {
	if s.MachineID == "" || s.MachineID != m.ID {
		return false
	}
	return m.OS == "darwin" || (s.Hostname != "" && s.Hostname == m.Hostname)
}

// markerRemotePath returns the remote path of the provenance marker.
func markerRemotePath(conn *host.Connection) string {
	remoteDir := strings.TrimSuffix(config.ExpandRemote(conn.Host.Dir), "/")
	return remoteDir + "/" + sourceMarkerFile
}

// destination is what a remote directory's marker says about the directory.
type destination struct {
	shared bool // more than one tree syncs there
	// mixed means that files of another tree may be there. Two trees can have
	// different files of the same size and time, which rsync takes for equal
	// unless it compares their checksums.
	mixed bool
}

// checkSourceMarker describes the remote dir for a sync from localDir, and
// warns when it was last synced from a different local tree or machine - the
// observable version of what used to be a silent clobber. A marker that can't
// be read may be another tree's, so the directory is shared and mixed then.
func checkSourceMarker(conn *host.Connection, localDir string, opts *SyncOptions) destination {
	if conn == nil || conn.Client == nil {
		return destination{}
	}

	othersFiles := destination{shared: true, mixed: true}
	stamp, err := MarkerStamp(conn)
	if err != nil {
		return othersFiles
	}
	if stamp == "" {
		return destination{} // no marker (first sync or old rr) - nothing to compare
	}
	var prev SourceMarker
	if err := json.Unmarshal([]byte(strings.TrimSpace(stamp)), &prev); err != nil {
		return othersFiles
	}

	current := filepath.Clean(localDir)
	if filepath.Clean(prev.SourcePath) == current && prev.syncedBy(localMachine(localDir)) {
		return destination{shared: prev.Shared, mixed: prev.Mixed == nil || *prev.Mixed}
	}
	if opts == nil || opts.Warn == nil {
		return othersFiles
	}

	prevDesc := prev.SourcePath
	if prev.Worktree != "" {
		prevDesc = fmt.Sprintf("worktree %s (%s)", prev.Worktree, prev.SourcePath)
	}
	if prev.Branch != "" {
		prevDesc += fmt.Sprintf(" on branch %s", prev.Branch)
	}

	remoteDir := config.ExpandRemote(conn.Host.Dir)
	opts.Warn(SyncWarning{
		Code: "source_mismatch",
		Message: fmt.Sprintf("remote %s was last synced from %s; now syncing from %s - the previous tree's changes there will be replaced",
			remoteDir, prevDesc, current),
		Details: map[string]interface{}{
			"code":              "source_mismatch",
			"remote_dir":        remoteDir,
			"previous_source":   prev.SourcePath,
			"previous_branch":   prev.Branch,
			"previous_worktree": prev.Worktree,
			"previous_hostname": prev.Hostname,
			"current_source":    current,
		},
	})
	return othersFiles
}

// MarkerStamp returns the raw text of the remote directory's provenance
// marker, or "" when there is none. Every sync writes a different one, so two
// equal stamps mean nobody synced to the directory in between.
//
// It returns an ErrSync error when the marker exists but is empty or can't be read, and
// when the host can't be asked, or host.Within's error when the host doesn't
// answer. A connection that runs in place has no marker.
func MarkerStamp(conn *host.Connection) (string, error) {
	if conn == nil || conn.InPlace() || conn.Client == nil {
		return "", nil
	}
	marker := markerRemotePath(conn)
	msg := "Couldn't read the sync marker " + marker
	quoted := util.ShellQuotePreserveTilde(marker)
	// A write that was cut short, or a full disk, leaves an empty one.
	answer, err := conn.Ask(context.Background(), answerLimit,
		fmt.Sprintf(`if [ -s %s ]; then cat %s; elif [ -e %s ]; then echo "it's empty" >&2; exit 1; fi`, quoted, quoted, quoted))
	if stderrors.Is(err, sshutil.ErrNoAnswer) {
		return "", err
	}
	if err != nil {
		return "", errors.WrapWithCode(err, errors.ErrSync, msg, "Check the SSH connection to the host.")
	}
	if answer.ExitCode != 0 {
		return "", errors.New(errors.ErrSync, msg,
			fmt.Sprintf("Remote error: %s", strings.TrimSpace(string(answer.Stderr))))
	}
	return string(answer.Stdout), nil
}

// writeSourceMarker records this sync's provenance on the remote. autoPrune is
// the project's sync.prune_worktrees setting, and dest is the directory as it is
// when this is called. Errors are storeMarker's.
func writeSourceMarker(conn *host.Connection, localDir string, autoPrune bool, dest destination) error {
	if conn == nil || conn.Client == nil {
		return nil
	}

	marker := buildSourceMarker(localDir, localMachine(localDir))
	_, marker.RemoteDir = splitRemoteDir(config.ExpandRemote(conn.Host.Dir))
	marker.AutoPrune = &autoPrune
	marker.Shared = dest.shared
	marker.Mixed = &dest.mixed
	return storeMarker(conn, marker)
}

// markUsedInterval is how old a marker's last use has to be before MarkUsed
// writes a new one. The idle limit counts in days.
const markUsedInterval = time.Hour

// MarkUsed records that a run which doesn't sync, such as rr exec, uses the
// host's project directory. Without it cleanup takes a directory that's only
// used that way for an idle one. Best-effort, like the marker itself: a
// directory without a readable marker is left as it is.
func MarkUsed(conn *host.Connection) {
	stamp, err := MarkerStamp(conn)
	if err != nil || stamp == "" {
		return
	}
	var marker SourceMarker
	if err := json.Unmarshal([]byte(strings.TrimSpace(stamp)), &marker); err != nil {
		return
	}
	if time.Since(marker.lastUsed()) < markUsedInterval {
		return
	}
	marker.UsedAt = time.Now()
	_ = storeMarker(conn, marker) // it only dates the last use, and the next command says so if the host is lost
}

// writeMarkerScript writes the marker. Cleanup takes a marker that hasn't changed
// for a directory that nobody has synced to. So when neither a new file nor the old
// one can be written, for example on a full disk, an empty one takes its place.
// Cleanup leaves a directory with a marker like that alone. The script fails if not
// even that worked, and right away when something other than a file is in the marker's
// place: a directory would take a new file in, and a link could lead to a file that
// isn't rr's.
const writeMarkerScript = `marker=%s; text=%s; new="$marker.new.$$"
if [ -L "$marker" ] || { [ -e "$marker" ] && [ ! -f "$marker" ]; }; then echo "it isn't a regular file" >&2; exit 1; fi
printf '%%s\n' "$text" > "$new" && mv -f "$new" "$marker" && exit
rm -f "$new"
chmod u+w "$marker" 2>/dev/null
printf '%%s\n' "$text" > "$marker" && exit
rm -f "$marker"
: > "$marker"`

// storeMarker writes marker to the host's project directory. It returns an ErrSync
// error when the host can't write it, because what's there then describes an earlier
// sync: cleanup could delete the directory, and the next sync could take another
// checkout's files for its own. It returns ErrLock when this run lost the host, and
// host.Within's error when the host doesn't answer.
func storeMarker(conn *host.Connection, marker SourceMarker) error {
	data, err := json.Marshal(marker)
	if err != nil {
		return errors.WrapWithCode(err, errors.ErrSync, "Couldn't describe this sync", "")
	}

	path := markerRemotePath(conn)
	writeCmd := fmt.Sprintf(writeMarkerScript, util.ShellQuotePreserveTilde(path), util.ShellQuote(string(data)))
	_, stderr, exitCode, err := execRecorded(conn, untilLimit(conn), "sh -c "+util.ShellQuote(writeCmd))
	msg := fmt.Sprintf("Couldn't record on %s which checkout this sync comes from", conn.Name)
	switch {
	case lostHost(err):
		return err
	case err != nil:
		return errors.WrapWithCode(err, errors.ErrSync, msg, "Check the SSH connection to the host.")
	case exitCode != 0:
		return errors.New(errors.ErrSync, msg,
			fmt.Sprintf("Make sure the login user can write %s. Remote error: %s", path, strings.TrimSpace(string(stderr))))
	}
	return nil
}

// buildSourceMarker gathers local provenance (path, machine, git state).
func buildSourceMarker(localDir string, self machine) SourceMarker {
	marker := SourceMarker{
		SourcePath: filepath.Clean(localDir),
		Hostname:   self.Hostname,
		MachineID:  self.ID,
		CloneID:    self.CloneID,
		SyncedAt:   time.Now(),
	}

	if wt := config.DetectWorktree(); wt.IsLinked {
		marker.Worktree = wt.Name
	}

	// Branch and HEAD are best-effort context
	if out, err := exec.Command("git", "-C", localDir, "rev-parse", "--abbrev-ref", "HEAD").Output(); err == nil {
		marker.Branch = strings.TrimSpace(string(out))
	}
	if out, err := exec.Command("git", "-C", localDir, "rev-parse", "HEAD").Output(); err == nil {
		marker.Head = strings.TrimSpace(string(out))
	}

	return marker
}
