package monitor

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/pkg/sshutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWatchOneLogin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, h := newFakeHostCollector(t)
		h.metricsTime = time.Second
		start := time.Now()
		count := 0
		err := c.Watch(t.Context(), 2*time.Second, 10*time.Second, func(due time.Time, samples []WatchSample) error {
			count++
			assert.Equal(t, start.Add(time.Duration(count)*2*time.Second), due)
			assert.Equal(t, due, time.Now())
			require.Len(t, samples, 1)
			assert.False(t, samples[0].Late)
			require.NoError(t, samples[0].Error)
			require.NotNil(t, samples[0].Metrics)
			assert.Equal(t, int64(16000000*1024), samples[0].Metrics.RAM.TotalBytes)
			return nil
		})
		require.NoError(t, err)
		assert.Equal(t, 5, count)
		assert.Len(t, h.dialed(), 1, "five readings should share one login")
	})
}

func TestWatchLateSampleOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, h := newFakeHostCollector(t)
		c.SetTimeout(2500 * time.Millisecond)
		h.metricsTime = 3 * time.Second // fits only with the sampling second
		var samples []WatchSample
		start := time.Now()
		err := c.Watch(t.Context(), 2*time.Second, 6*time.Second, func(_ time.Time, line []WatchSample) error {
			require.Len(t, line, 1)
			samples = append(samples, line[0])
			if len(samples) == 2 {
				h.hold.Store(1) // the next sample waits until the watch closes its session
			}
			assert.Equal(t, time.Duration(len(samples))*2*time.Second, time.Since(start), "slow host delayed a line")
			return nil
		})
		require.NoError(t, err)
		require.Len(t, samples, 3)
		assert.True(t, samples[0].Late)
		require.NoError(t, samples[1].Error, "the interval must not cancel a late sample")
		require.NotNil(t, samples[1].Metrics)
		assert.False(t, samples[1].Late)
		assert.True(t, samples[2].Late, "the next sample is still in flight")
		assert.Nil(t, samples[2].Metrics, "the late sample appeared twice")
		assert.Len(t, h.dialed(), 1)
	})
}

func TestWatchRecoversWhileOtherHostKeepsReporting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		steady, stalls := startFakeHost(t), startFakeHost(t)
		c := NewCollector(map[string]config.Host{"a": {}, "b": {}})
		defer c.Close()
		c.pool.dial = func(alias string) (*sshutil.Client, string, error) {
			if alias == "a" {
				return steady.dial(alias)
			}
			return stalls.dial(alias)
		}
		c.SetTimeout(2 * time.Second)
		var samples []WatchSample
		err := c.Watch(t.Context(), 2*time.Second, 8*time.Second, func(_ time.Time, line []WatchSample) error {
			require.Len(t, line, 2)
			assert.Equal(t, "a", line[0].Alias)
			require.NoError(t, line[0].Error)
			require.NotNil(t, line[0].Metrics)
			assert.Equal(t, "b", line[1].Alias)
			samples = append(samples, line[1])
			if len(samples) == 1 {
				stalls.dropTraffic()
			}
			return nil
		})
		require.NoError(t, err)
		require.Len(t, samples, 4)
		assert.NotNil(t, samples[0].Metrics)
		assert.True(t, samples[1].Late)
		require.ErrorIs(t, samples[2].Error, context.DeadlineExceeded)
		assert.Contains(t, samples[2].Error.Error(), "'b' timed out")
		assert.NotNil(t, samples[3].Metrics)
		assert.Len(t, stalls.dialed(), 2)
		assert.Len(t, steady.dialed(), 1)
	})
}
