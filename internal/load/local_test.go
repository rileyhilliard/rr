//go:build darwin || linux

package load

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/host"
)

func TestLoadLocalHost(t *testing.T) {
	conn := host.NewLocalHostConnection("dev", config.Host{Local: true})
	p, err := read(t.Context(), conn.Client)
	require.NoError(t, err)
	assert.Positive(t, p.cores)
	assert.Positive(t, p.mem)
	assert.LessOrEqual(t, p.mem, 100.0)
}
