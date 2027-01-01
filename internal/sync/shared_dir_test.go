package sync

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/rileyhilliard/rr/internal/config"
)

func TestWhySharedDir(t *testing.T) {
	on, off := true, false
	tests := []struct {
		name      string
		host      config.Host
		isolation *bool
		want      string
	}{
		{"each worktree has its own", config.Host{Dir: "~/rr/${PROJECT}"}, nil, ""},
		{"isolation is on", config.Host{Dir: "~/rr/${PROJECT}"}, &on, ""},
		{"isolation is off", config.Host{Dir: "~/rr/${PROJECT}"}, &off,
			"Worktrees share that directory because sync.worktree_isolation is false"},
		{"one directory for everything", config.Host{Dir: "~/work"}, nil,
			"Every project and worktree uses that directory because the host's dir has no ${PROJECT}"},
		{"both", config.Host{Dir: "~/work"}, &off,
			"Every project and worktree uses that directory because the host's dir has no ${PROJECT}"},
		{"a local host runs in the checkout", config.Host{Local: true}, &off, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, WhySharedDir(tt.host, config.SyncConfig{WorktreeIsolation: tt.isolation}))
		})
	}
}
