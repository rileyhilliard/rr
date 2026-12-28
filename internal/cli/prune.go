package cli

import (
	"fmt"
	"os"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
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
	Status  string             `json:"status"`            // pruned | clean | skipped | failed
	Reason  string             `json:"reason,omitempty"`  // why it was skipped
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
	outcomes := make([]hostPruneOutcome, 0, len(hostOrder))
	for _, name := range hostOrder {
		outcomes = append(outcomes, pruneHost(name, hosts[name], resolved.ProjectRoot, pruneOpts))
	}

	failed := 0
	for _, o := range outcomes {
		if o.Status == "failed" {
			failed++
		}
	}

	if PrettyMode() {
		for _, o := range outcomes {
			printPruneOutcome(o, opts.DryRun)
		}
	} else {
		_ = WriteJSONSuccess(os.Stdout, map[string]interface{}{
			"hosts":   outcomes,
			"dry_run": opts.DryRun,
			"failed":  failed,
		})
	}

	if failed > 0 {
		return errors.New(errors.ErrSync,
			"Some hosts could not be pruned",
			"The error for each host says why. Fix those and run rr prune again.")
	}
	return nil
}

// pruneHost connects to one host and prunes it.
func pruneHost(hostName string, hostCfg config.Host, projectRoot string, opts rrsync.PruneOptions) hostPruneOutcome {
	outcome := hostPruneOutcome{Host: hostName}

	// A local host runs in the checkout itself: nothing was synced to it,
	// so there's nothing to check.
	if hostCfg.Local {
		outcome.Status = "skipped"
		outcome.Reason = "in_place"
		return outcome
	}

	var conn *host.Connection
	var connErr error
	for _, alias := range hostCfg.SSH {
		client, latency, err := host.ProbeAndConnect(alias, 5*time.Second)
		if err == nil {
			conn = &host.Connection{Name: hostName, Alias: alias, Client: client, Host: hostCfg, Latency: latency}
			break
		}
		connErr = err
	}
	if conn == nil {
		outcome.Status = "failed"
		outcome.Error = fmt.Sprintf("could not connect: %v", connErr)
		return outcome
	}
	defer conn.Close()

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
