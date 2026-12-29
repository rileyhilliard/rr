//go:build darwin || linux

package load

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/host"
)

func TestLoadLocalHost(t *testing.T) {
	conn := host.NewLocalHostConnection("dev", config.Host{Local: true})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	p, err := read(ctx, conn.Client)
	require.NoError(t, err)
	assert.Positive(t, p.cores)
	assert.Positive(t, p.mem)
	assert.LessOrEqual(t, p.mem, 100.0)
}
