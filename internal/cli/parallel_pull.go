package cli

import (
	"context"
	"io"
	"path/filepath"
	"strings"
	"sync/atomic"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/parallel"
	"github.com/rileyhilliard/rr/internal/parallel/logs"
	rrsync "github.com/rileyhilliard/rr/internal/sync"
)

// subtaskPuller runs each subtask's `pull:` as soon as it has run, whatever its
// exit code, while it still has its slot on the host: later the files could be
// another run's. Subtasks don't wait for each other's pulls, on one host or
// several.
type subtaskPuller struct {
	hosts    map[string]config.Host
	localDir string // where a bare local run's subtasks ran
	pull     pullFunc
	notices  *parallelSyncNotices

	interrupted atomic.Bool // the user stopped rr during a pull
}

// pullFiles is a parallel.Config.AfterTask. It pulls from the host the subtask
// ran on, through the alias that reached it. Ctrl+C ends ctx and with it the
// pull. The files land in <dest>/<stem>/, where <stem> is its log file's name
// without .log (see subtaskPullDir), so shards with the same output paths don't
// overwrite each other locally. A subtask that ran in place (on a local host,
// or bare with --local and no local host) is copied from the dir it ran in.
//
// A failed pull is reported but doesn't change the run's exit code, same as
// single tasks.
func (p *subtaskPuller) pullFiles(ctx context.Context, task parallel.TaskInfo, result parallel.TaskResult) {
	if len(task.Pull) == 0 {
		return
	}
	opts := rrsync.PullOptions{Patterns: subtaskPullItems(task.Pull, subtaskPullDir(task))}
	hostCfg, known := p.hosts[result.Host]
	switch {
	case known && hostCfg.Local:
		p.report(ctx, &host.Connection{Name: result.Host, Alias: result.Alias, Host: hostCfg}, opts, inPlacePull(hostCfg.Dir), task.Name)
	case known:
		p.report(ctx, &host.Connection{Name: result.Host, Alias: result.Alias, Host: hostCfg}, opts, p.pull, task.Name)
	case result.Host == host.LocalAlias: // bare local run (no local host)
		p.report(ctx, host.LocalRunConnection("", config.Host{}, ""), opts, inPlacePull(p.localDir), task.Name)
	}
}

// report pulls and reports it. Pretty mode pulls now and holds the lines until
// the live display has closed.
func (p *subtaskPuller) report(ctx context.Context, conn *host.Connection, opts rrsync.PullOptions, pull pullFunc, taskName string) {
	if !PrettyMode() {
		pullAndReport(ctx, conn, opts, pull, taskName)
	} else {
		err := pull(ctx, conn, opts, nil)
		alreadyDone := func(context.Context, *host.Connection, rrsync.PullOptions, io.Writer) error { return err }
		p.notices.later(func() { pullAndReport(ctx, conn, opts, alreadyDone, taskName) })
	}
	if ctx.Err() != nil {
		p.interrupted.Store(true)
	}
}

// subtaskPullDir names the directory a subtask's pulled files land in: the
// stem of its log file, <name>_<index> with the characters logs replaces in
// file names (/ \ : * ? " < > |) turned into '-'. The index is unique within
// the run and the stem ends in it, so no two subtasks share a directory, even
// a task listed twice or one named like another's stem, and a name with a
// slash stays one level deep.
func subtaskPullDir(t parallel.TaskInfo) string {
	return strings.TrimSuffix(filepath.Base(logs.TaskLogPath("", t.Name, t.Index)), ".log")
}

// subtaskPullItems rewrites a subtask's pull items so each lands in
// <dest>/<dir>/ (./<dir>/ when dest is unset).
func subtaskPullItems(items []config.PullItem, dir string) []config.PullItem {
	out := make([]config.PullItem, 0, len(items))
	for _, item := range items {
		dest := item.Dest
		if dest == "" {
			dest = "."
		}
		out = append(out, config.PullItem{Src: item.Src, Dest: filepath.Join(rrsync.ResolveDest(dest), dir)})
	}
	return out
}
