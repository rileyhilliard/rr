package cli

import (
	stderrors "errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/lock"
	rrsync "github.com/rileyhilliard/rr/internal/sync"
	"github.com/rileyhilliard/rr/internal/ui"
)

// PruneOptions holds options for the prune command.
type PruneOptions struct {
	Host   string // Specific host (empty for every project host)
	DryRun bool   // List candidates without removing them
}

// hostPruneOutcome records the result of pruning one host.
type hostPruneOutcome struct {
	Host    string             `json:"host"`
	Status  string             `json:"status"`            // pruned | clean | busy | skipped | failed
	Reason  string             `json:"reason,omitempty"`  // why it was skipped, or who keeps it busy
	Removed []rrsync.PrunedDir `json:"removed,omitempty"` // set on a failed host too, when some went
	Error   string             `json:"error,omitempty"`
}

// pruneCommand removes the synced directories nothing needs any more from the
// project's hosts. Syncs do this by themselves on the host they use (see
// sync.prune_worktrees); the command covers hosts no sync has reached lately,
// directories an older rr synced, and --dry-run.
func pruneCommand(opts PruneOptions) error {
	resolved, err := config.LoadResolved(Config())
	if err != nil {
		return err
	}
	if resolved.ProjectRoot == "" {
		return errors.New(errors.ErrConfig,
			"No project found",
			"Run rr prune from inside a project with a .rr.yaml.")
	}
	if err := config.ValidateGlobal(resolved.Global); err != nil {
		return err
	}

	// ResolveHosts validates --host against the global config and returns
	// just that host when set.
	hostOrder, hosts, err := config.ResolveHosts(resolved, opts.Host)
	if err != nil {
		return err
	}
	if len(hostOrder) == 0 {
		return errors.New(errors.ErrConfig,
			"No remote hosts to prune",
			"Prune only applies to remote hosts. Add hosts to ~/.rr/config.yaml.")
	}

	pruneOpts := rrsync.PruneOptions{
		DryRun:    opts.DryRun,
		Requested: true,
		IdleAfter: config.PruneIdleAfter(resolved),
	}
	lockCfg := resolved.Project.Lock
	outcomes := make([]hostPruneOutcome, 0, len(hostOrder))
	for _, name := range hostOrder {
		outcomes = append(outcomes, pruneHost(name, hosts[name], resolved.ProjectRoot, lockCfg, pruneOpts))
	}

	busy, failed := hostsWithStatus(outcomes, "busy"), hostsWithStatus(outcomes, "failed")
	failure := unprunedHostsError(busy, failed)
	if PrettyMode() {
		for _, o := range outcomes {
			printPruneOutcome(o, opts.DryRun)
		}
		return failure
	}
	return writePruneJSON(os.Stdout, outcomes, opts.DryRun, len(busy), len(failed), failure)
}

// writePruneJSON writes the prune report, including the per-host outcomes when
// some hosts could not be pruned.
func writePruneJSON(w io.Writer, outcomes []hostPruneOutcome, dryRun bool, busy, failed int, failure error) error {
	return writeJSONReport(w, map[string]interface{}{
		"hosts":   outcomes,
		"dry_run": dryRun,
		"busy":    busy,
		"failed":  failed,
	}, failure)
}

// hostsWithStatus returns the names of the hosts whose outcome is status.
func hostsWithStatus(outcomes []hostPruneOutcome, status string) []string {
	var names []string
	for _, o := range outcomes {
		if o.Status == status {
			names = append(names, o.Host)
		}
	}
	return names
}

// unprunedHostsError is what rr prune ends with when it had to leave hosts
// out: ErrSync when any failed, ErrLock when they were only busy, or nil.
func unprunedHostsError(busy, failed []string) error {
	busyMessage := fmt.Sprintf("Not pruned because another run is using it: %s", strings.Join(busy, ", "))
	const retryLater = "Run rr prune again later."
	switch {
	case len(failed) == 0 && len(busy) == 0:
		return nil
	case len(failed) == 0:
		return errors.New(errors.ErrLock, busyMessage, retryLater)
	}
	message := fmt.Sprintf("Could not be pruned: %s", strings.Join(failed, ", "))
	if len(busy) > 0 {
		message += ". " + busyMessage
	}
	return errors.New(errors.ErrSync, message,
		"The error for each host says why. Fix those and run rr prune again.")
}

// pruneDialTimeout is how long to wait for each host's connection.
const pruneDialTimeout = 5 * time.Second

// pruneHost connects to one host and prunes it.
func pruneHost(hostName string, hostCfg config.Host, projectRoot string, lockCfg config.LockConfig, opts rrsync.PruneOptions) hostPruneOutcome {
	// A local host runs in the checkout itself: nothing was synced to it,
	// so there's nothing to check.
	if hostCfg.Local {
		return hostPruneOutcome{Host: hostName, Status: "skipped", Reason: "in_place"}
	}

	selector := host.NewSelector(map[string]config.Host{hostName: hostCfg})
	selector.SetTimeout(pruneDialTimeout)
	conn, err := selector.SelectHost(hostName)
	if err != nil {
		return hostPruneOutcome{Host: hostName, Status: "failed", Error: fmt.Sprintf("could not connect: %v", err)}
	}
	defer conn.Close()
	return pruneConnectedHost(conn, projectRoot, lockCfg, opts)
}

// pruneConnectedHost prunes the host behind conn, holding its lock. The markers
// can't tell that a run is using its directory: they only say when one last
// started. A busy host is left for later. A dry run
// changes nothing, so it doesn't need the lock.
func pruneConnectedHost(conn *host.Connection, projectRoot string, lockCfg config.LockConfig, opts rrsync.PruneOptions) hostPruneOutcome {
	outcome := hostPruneOutcome{Host: conn.Name}
	if lockCfg.Enabled && !opts.DryRun {
		hostLock, err := lock.TryAcquire(conn, lockCfg, "prune", lock.WithExclusive(true),
			lock.WithWarnFunc(lockWarn(conn.Name)), slowHostNotice("lock", conn.Name, nil))
		if stderrors.Is(err, lock.ErrLocked) {
			outcome.Status = "busy"
			outcome.Reason = describeBusyHost(conn, lockCfg)
			return outcome
		}
		if err != nil {
			outcome.Status = "failed"
			outcome.Error = err.Error()
			return outcome
		}
		hostLock.StartHeartbeat()
		defer releaseCleanupLock(hostLock, conn.Name)
	}

	removed, err := rrsync.Prune(conn, projectRoot, opts)
	outcome.Removed = removed
	switch {
	case err != nil:
		outcome.Status = "failed"
		outcome.Error = err.Error()
	case len(removed) == 0:
		outcome.Status = "clean"
	default:
		outcome.Status = "pruned"
	}
	return outcome
}

// describeBusyHost says who holds the host's lock. Nobody does when the lock is
// free but other runs are in line for it, or when it was just given back.
func describeBusyHost(conn *host.Connection, lockCfg config.LockConfig) string {
	if holder := lock.GetLockInfo(conn, lockCfg); holder != nil {
		return holder.Describe()
	}
	return "another run is about to use it"
}

// releaseCleanupLock gives the host back. When that fails, the cleanup is still
// done, so it's only a warning.
func releaseCleanupLock(hostLock *lock.Lock, hostName string) {
	if err := hostLock.Release(); err != nil {
		lockWarn(hostName)(fmt.Sprintf("Couldn't release the lock on %s: %v", hostName, err))
	}
}

// printPruneOutcome prints one host's result, then the directories removed
// there. A failed host can have both.
func printPruneOutcome(o hostPruneOutcome, dryRun bool) {
	verb := "removed"
	if dryRun {
		verb = "would remove"
	}
	switch o.Status {
	case "pruned":
		fmt.Printf("%s %s: %s %d synced dir(s)\n", ui.SymbolSuccess, o.Host, verb, len(o.Removed))
	case "clean":
		fmt.Printf("%s %s: nothing to remove\n", ui.SymbolPending, o.Host)
	case "busy":
		fmt.Printf("%s %s: busy, not pruned: %s\n", ui.SymbolSkipped, o.Host, o.Reason)
	case "skipped":
		fmt.Printf("%s %s: skipped (local host, runs in place; nothing synced to prune)\n", ui.SymbolSkipped, o.Host)
	default:
		fmt.Printf("%s %s: %s\n", ui.SymbolFail, o.Host, o.Error)
		if len(o.Removed) > 0 {
			fmt.Printf("  %s the rest:\n", verb)
		}
	}
	for _, dir := range o.Removed {
		fmt.Printf("    %s (%s)\n", dir.Dir, describePrunedDir(dir))
	}
}

// describePrunedDir says in words why a directory isn't needed any more, with
// its source and last sync when they're known.
func describePrunedDir(dir rrsync.PrunedDir) string {
	lastSync := ""
	if !dir.SyncedAt.IsZero() {
		lastSync = dir.SyncedAt.Local().Format(time.DateOnly)
	}
	switch dir.Reason {
	case rrsync.PruneWorktreeGone:
		if dir.Source == "" || lastSync == "" {
			return "its git worktree is gone"
		}
		return fmt.Sprintf("git worktree %s is gone, last synced %s", dir.Source, lastSync)
	case rrsync.PruneSourceGone:
		return fmt.Sprintf("%s no longer exists, last synced %s", dir.Source, lastSync)
	case rrsync.PruneIdle:
		return fmt.Sprintf("not synced from %s since %s", dir.Source, lastSync)
	default:
		return string(dir.Reason)
	}
}
