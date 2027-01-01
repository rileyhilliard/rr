package monitor

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/logins"
	"github.com/rileyhilliard/rr/pkg/sshutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewPool(t *testing.T) {
	hosts := map[string]config.Host{
		"test": {SSH: []string{"localhost"}},
	}

	tests := []struct {
		name    string
		timeout time.Duration
	}{
		{
			name:    "default timeout",
			timeout: 0,
		},
		{
			name:    "custom timeout",
			timeout: 5 * time.Second,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pool := NewPool(hosts, tt.timeout)
			assert.NotNil(t, pool)
			assert.NotNil(t, pool.connections)
			assert.NotNil(t, pool.hosts)
			assert.Empty(t, pool.connections)

			if tt.timeout == 0 {
				assert.Equal(t, 10*time.Second, pool.timeout)
			} else {
				assert.Equal(t, tt.timeout, pool.timeout)
			}
		})
	}
}

func TestPoolClose(t *testing.T) {
	hosts := map[string]config.Host{}
	pool := NewPool(hosts, 10*time.Second)
	assert.NotNil(t, pool)

	// Close empty pool should not panic
	pool.Close()
	assert.Empty(t, pool.connections)
}

// Note: Tests that need a connection are in remote_round_test.go, which runs an
// in-process SSH server. The following tests verify the pool behavior without
// actual connections.

func TestPoolConcurrency(t *testing.T) {
	hosts := map[string]config.Host{}
	pool := NewPool(hosts, 10*time.Second)
	done := make(chan bool)

	// Concurrent access should not race
	for i := 0; i < 10; i++ {
		go func() {
			pool.GetConnectedVia("test")
			pool.CloseClient("test", &sshutil.Client{})
			done <- true
		}()
	}

	for i := 0; i < 10; i++ {
		<-done
	}

	pool.Close()
}

// Even a single address goes through the host probe, so the monitor can
// report which alias failed and why.
func TestPool_SingleAddressKeepsProbeError(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("RR_TEST_SSH_KEY", filepath.Join(t.TempDir(), "missing"))
	pool := NewPool(map[string]config.Host{"box": {SSH: []string{"lan"}}}, time.Second)
	t.Cleanup(pool.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	for name, address := range map[string]string{"box": "lan", "direct": "direct"} {
		_, err := pool.Get(ctx, name)
		var probe *host.ProbeError
		require.ErrorAs(t, err, &probe)
		assert.Equal(t, address, probe.SSHAlias)
	}
}

// A host with slots may be logged in to more often (see logins.WithSlots).
func TestPool_DialsWithTheHostsSlots(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("TMPDIR", home)
	prev := logins.Default
	t.Cleanup(func() { logins.Default = prev })
	now := time.Now()
	waited := false
	logins.Default = &logins.Limiter{
		Now:  func() time.Time { return now },
		Wait: func(context.Context, time.Duration) error { waited = true; return context.Canceled },
	}
	for range 20 {
		turn, err := logins.Default.Before(t.Context(), "127.0.0.1:1", true)
		require.NoError(t, err)
		turn.Finish(true)
	}
	slots := 2
	pool := NewPool(map[string]config.Host{"box": {SSH: []string{"127.0.0.1:1"}, Slots: &slots}}, time.Second)

	_, _, err := pool.dialHost("box")
	require.Error(t, err, "nothing listens there")
	assert.False(t, waited)
}
