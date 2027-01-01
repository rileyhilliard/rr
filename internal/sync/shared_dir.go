package sync

// Explains why runs from different checkouts end up in one directory on a host,
// which keeps them from using its slots at the same time.

import (
	"strings"

	"github.com/rileyhilliard/rr/internal/config"
)

// WhySharedDir says which setting makes checkouts share their directory on h, as
// a sentence without a full stop that follows one about that directory. It's
// empty when each has its own.
func WhySharedDir(h config.Host, cfg config.SyncConfig) string {
	switch {
	case h.Local: // runs there work in their own checkout
		return ""
	case !strings.Contains(h.Dir, "${PROJECT}"):
		return "Every project and worktree uses that directory because the host's dir has no ${PROJECT}"
	case cfg.WorktreeIsolation != nil && !*cfg.WorktreeIsolation:
		return "Worktrees share that directory because sync.worktree_isolation is false"
	}
	return ""
}
