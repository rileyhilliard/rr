package load

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/pkg/sshutil"
)

type stalledClient struct {
	*host.LocalClient
	opens   int
	release chan struct{}
	closed  bool
}

func (c *stalledClient) Close() error {
	c.closed = true
	return nil
}

func (c *stalledClient) NewSession() (sshutil.Session, error) {
	c.opens++
	if c.opens == 4 && c.release != nil {
		<-c.release
	}
	return fixtureSession(c.opens), nil
}

type fixtureSession int

func (fixtureSession) Close() error { return nil }

func (s fixtureSession) Output(string) ([]byte, error) {
	if s == 2 {
		return []byte("truncated"), nil
	}
	return []byte("CPU usage: 50% user, 0% sys, 50% idle\n---\nPages active: 1.\nhw.memsize: 32768\n---\n2\n"), nil
}

func TestLoadHungSample(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := &stalledClient{LocalClient: host.NewLocalClient(), release: make(chan struct{})}
		defer close(c.release)
		conn := &host.Connection{Client: c}
		var sampler Sampler
		stop := sampler.Start(t.Context(), conn)
		<-time.After(21 * time.Second)
		synctest.Wait()
		require.Equal(t, 4, c.opens)
		result := make(chan *Summary, 1)
		go func() { result <- stop() }()
		select {
		case got := <-result:
			assert.Equal(t, &Summary{Cores: 2, CPUAvg: 50, CPUPeak: 50, MemPeak: 50, Samples: 2, Gaps: 1}, got)
		case <-time.After(time.Second):
			t.Fatal("result waited for the hung sample")
		}
		assert.False(t, c.closed)
		assert.True(t, conn.Alive())
		stop = sampler.Start(t.Context(), conn)
		<-time.After(12 * time.Second)
		assert.Nil(t, stop())
		assert.Equal(t, 4, c.opens, "another session opened while the first was still waiting")
	})
}

func TestLoadShortAndLocalRuns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := &stalledClient{LocalClient: host.NewLocalClient()}
		conn := &host.Connection{Client: c}
		var sampler Sampler
		stop := sampler.Start(t.Context(), conn)
		<-time.After(4 * time.Second)
		assert.Nil(t, stop())
		assert.Zero(t, c.opens)
		stop = sampler.Start(t.Context(), conn)
		<-time.After(9 * time.Second)
		assert.Nil(t, stop(), "one reading isn't enough")
		assert.Equal(t, 1, c.opens)
		for _, reason := range []string{host.LocalReasonFlag, host.LocalReasonHostsUnreachable} {
			local := host.LocalRunConnection("dev", config.Host{Local: true}, reason)
			local.Client = c
			stop = sampler.Start(t.Context(), local)
			<-time.After(12 * time.Second)
			assert.Nil(t, stop())
			assert.Equal(t, 1, c.opens)
		}
	})
}

// slowClient answers a request after a second, as top does.
type slowClient struct {
	*host.LocalClient
	opens, running, mostRunning int
}

func (c *slowClient) NewSession() (sshutil.Session, error) {
	c.opens++
	c.running++
	c.mostRunning = max(c.mostRunning, c.running)
	return slowSession{c}, nil
}

type slowSession struct{ client *slowClient }

func (slowSession) Close() error { return nil }

func (s slowSession) Output(command string) ([]byte, error) {
	<-time.After(time.Second)
	s.client.running--
	return fixtureSession(1).Output(command)
}

// Subtasks that run on a host together all get a load, for one request at a time.
func TestLoadOfCommandsThatRunTogether(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := &slowClient{LocalClient: host.NewLocalClient()}
		conn := &host.Connection{Client: c}
		var sampler Sampler
		first := sampler.Start(t.Context(), conn)
		second := sampler.Start(t.Context(), conn)
		<-time.After(500 * time.Millisecond)
		third := sampler.Start(t.Context(), conn)

		<-time.After(15 * time.Second) // in the middle of the third reading
		assert.Equal(t, &Summary{Cores: 2, CPUAvg: 50, CPUPeak: 50, MemPeak: 50, Samples: 2}, first())
		<-time.After(2 * time.Second)

		whole := &Summary{Cores: 2, CPUAvg: 50, CPUPeak: 50, MemPeak: 50, Samples: 3}
		assert.Equal(t, whole, second(), "the first command's end cut off a reading that others wait for")
		assert.Equal(t, whole, third())
		assert.Equal(t, 3, c.opens)
		assert.Equal(t, 1, c.mostRunning)
	})
}
