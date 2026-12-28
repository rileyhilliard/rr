package monitor

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/pkg/sshutil"
)

// roundDeadline bounds how long a test waits for a collection round. A round
// that never returns is the bug these tests guard against.
const roundDeadline = 10 * time.Second

// droppableConn is a TCP connection whose traffic can be dropped silently, as
// when a host loses power: writes seem to succeed and nothing comes back.
type droppableConn struct {
	net.Conn
	dropped atomic.Bool
	lost    atomic.Int32 // writes made since the traffic was dropped
	closed  atomic.Bool
}

func (c *droppableConn) Read(b []byte) (int, error) {
	for {
		n, err := c.Conn.Read(b)
		if err != nil || !c.dropped.Load() {
			return n, err
		}
	}
}

func (c *droppableConn) Write(b []byte) (int, error) {
	if c.dropped.Load() {
		c.lost.Add(1)
		return len(b), nil
	}
	return c.Conn.Write(b)
}

func (c *droppableConn) Close() error {
	c.closed.Store(true)
	return c.Conn.Close()
}

// fakeHost is an in-process SSH server that answers the monitor's commands
// with a Linux fixture.
type fakeHost struct {
	addr   string
	config *ssh.ServerConfig

	mu     sync.Mutex
	conns  []*droppableConn // the client side of every connection dialed
	dropOn string           // drop all traffic on the next command containing this
}

func startFakeHost(t *testing.T) *fakeHost {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	signer, err := ssh.NewSignerFromKey(key)
	require.NoError(t, err)
	serverConfig := &ssh.ServerConfig{NoClientAuth: true}
	serverConfig.AddHostKey(signer)

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	h := &fakeHost{addr: listener.Addr().String(), config: serverConfig}
	t.Cleanup(func() {
		listener.Close()
		for _, conn := range h.dialed() {
			conn.Close()
		}
	})

	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go h.serve(conn)
		}
	}()
	return h
}

func (h *fakeHost) serve(conn net.Conn) {
	defer conn.Close()
	_, channels, requests, err := ssh.NewServerConn(conn, h.config)
	if err != nil {
		return
	}
	go ssh.DiscardRequests(requests)
	for newChannel := range channels {
		channel, channelRequests, err := newChannel.Accept()
		if err != nil {
			return
		}
		go h.serveSession(channel, channelRequests)
	}
}

func (h *fakeHost) serveSession(channel ssh.Channel, requests <-chan *ssh.Request) {
	defer channel.Close()
	for request := range requests {
		if request.Type != "exec" {
			_ = request.Reply(false, nil)
			continue
		}
		var exec struct{ Command string }
		if err := ssh.Unmarshal(request.Payload, &exec); err != nil {
			return
		}
		h.dropIfArmed(exec.Command)
		_ = request.Reply(true, nil)
		_, _ = channel.Write([]byte(fakeHostOutput(exec.Command)))
		_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
		return
	}
}

func fakeHostOutput(command string) string {
	switch {
	case command == PlatformDetectCommand():
		return "Linux\n"
	case command == "echo 1":
		return "1\n"
	case strings.Contains(command, "sleep 1"):
		return buildLinuxSnapshotFixture()
	default:
		separator := "\n" + OutputSeparator + "\n"
		sections := strings.Split(buildLinuxSnapshotFixture(), separator)
		return strings.Join(sections[SnapshotPrimeSections(PlatformLinux):], separator)
	}
}

// dial connects a client to the host, in the shape of Pool.dial.
func (h *fakeHost) dial(alias string) (*sshutil.Client, string, error) {
	tcp, err := net.Dial("tcp", h.addr)
	if err != nil {
		return nil, "", err
	}
	conn := &droppableConn{Conn: tcp}
	h.mu.Lock()
	h.conns = append(h.conns, conn)
	h.mu.Unlock()

	sshConn, channels, requests, err := ssh.NewClientConn(conn, h.addr, &ssh.ClientConfig{
		User:            "test",
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
	})
	if err != nil {
		conn.Close()
		return nil, "", err
	}
	return &sshutil.Client{Client: ssh.NewClient(sshConn, channels, requests), Host: alias, Address: h.addr}, "via-" + alias, nil
}

func (h *fakeHost) dialed() []*droppableConn {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]*droppableConn(nil), h.conns...)
}

// dropTraffic silently drops the traffic of every open connection. New
// connections work.
func (h *fakeHost) dropTraffic() {
	for _, conn := range h.dialed() {
		conn.dropped.Store(true)
	}
}

// dropTrafficOn arms a one-time dropTraffic for the next matching command.
func (h *fakeHost) dropTrafficOn(command string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.dropOn = command
}

func (h *fakeHost) dropIfArmed(command string) {
	h.mu.Lock()
	armed := h.dropOn != "" && strings.Contains(command, h.dropOn)
	if armed {
		h.dropOn = ""
	}
	h.mu.Unlock()
	if armed {
		h.dropTraffic()
	}
}

func newFakeHostCollector(t *testing.T) (*Collector, *fakeHost) {
	t.Helper()
	h := startFakeHost(t)
	c := NewCollector(map[string]config.Host{"box": {SSH: []string{"box"}}})
	c.pool.dial = h.dial
	t.Cleanup(c.Close)
	return c, h
}

// round is one way the monitor collects from its hosts.
type round struct {
	name string
	run  func(c *Collector, ctx context.Context) []HostResult
}

var rounds = []round{
	{name: "dashboard", run: func(c *Collector, ctx context.Context) []HostResult {
		var results []HostResult
		for r := range c.CollectStreaming(ctx) {
			results = append(results, r)
		}
		return results
	}},
	{name: "snapshot", run: func(c *Collector, ctx context.Context) []HostResult {
		return c.CollectSnapshot(ctx)
	}},
}

// collect runs a round that has timeout to finish and fails the test if it
// doesn't return.
func collect(t *testing.T, r round, c *Collector, timeout time.Duration) []HostResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	defer cancel()
	done := make(chan []HostResult, 1)
	go func() { done <- r.run(c, ctx) }()
	select {
	case results := <-done:
		return results
	case <-time.After(roundDeadline):
		require.FailNow(t, "the round never returned after its timeout")
		return nil
	}
}

func requireCollected(t *testing.T, results []HostResult) {
	t.Helper()
	require.Len(t, results, 1)
	require.NoError(t, results[0].Error)
	require.NotNil(t, results[0].Metrics)
	assert.Equal(t, int64(16000000*1024), results[0].Metrics.RAM.TotalBytes)
	assert.Equal(t, "via-box", results[0].ConnectedVia)
	assert.Positive(t, results[0].Latency)
}

// A connection whose traffic is silently dropped ends the round at its
// timeout, whichever step it's in, and the next round reconnects.
func TestRemoteRound_RecoversFromDroppedTraffic(t *testing.T) {
	steps := []struct {
		name string
		drop func(t *testing.T, r round, c *Collector, h *fakeHost)
	}{
		{name: "between rounds", drop: func(t *testing.T, r round, c *Collector, h *fakeHost) {
			requireCollected(t, collect(t, r, c, roundDeadline))
			h.dropTraffic()
		}},
		{name: "detecting the platform", drop: func(_ *testing.T, _ round, _ *Collector, h *fakeHost) {
			h.dropTrafficOn(PlatformDetectCommand())
		}},
		{name: "probing latency", drop: func(_ *testing.T, _ round, _ *Collector, h *fakeHost) {
			h.dropTrafficOn("echo 1")
		}},
		{name: "running the metrics command", drop: func(_ *testing.T, _ round, _ *Collector, h *fakeHost) {
			h.dropTrafficOn(selfProcessMarker)
		}},
	}

	for _, r := range rounds {
		for _, step := range steps {
			t.Run(r.name+"/"+step.name, func(t *testing.T) {
				t.Parallel()
				c, h := newFakeHostCollector(t)
				step.drop(t, r, c, h)

				results := collect(t, r, c, 2*time.Second)
				require.Len(t, results, 1)
				require.ErrorIs(t, results[0].Error, context.DeadlineExceeded)
				assert.Contains(t, results[0].Error.Error(), "Collecting metrics from 'box' timed out")

				requireCollected(t, collect(t, r, c, roundDeadline))
				assert.Len(t, h.dialed(), 2, "one reconnect")
			})
		}
	}
}

// The end of a round that finished in time leaves its connection open.
func TestRemoteRound_KeepsAHealthyConnection(t *testing.T) {
	for _, r := range rounds {
		t.Run(r.name, func(t *testing.T) {
			t.Parallel()
			c, h := newFakeHostCollector(t)

			for range 3 {
				requireCollected(t, collect(t, r, c, roundDeadline))
			}

			conns := h.dialed()
			require.Len(t, conns, 1, "every round reuses the first connection")
			assert.Never(t, conns[0].closed.Load, 200*time.Millisecond, 10*time.Millisecond)
		})
	}
}

// Dashboard rounds overlap and share a connection. Losing it counts as one
// failure, or a single drop would put the host in its 30s backoff.
func TestCollectStreaming_OverlappingRoundsReportALostConnectionOnce(t *testing.T) {
	t.Parallel()
	c, h := newFakeHostCollector(t)
	requireCollected(t, collect(t, rounds[0], c, roundDeadline))
	h.dropTraffic()

	first, endFirst := context.WithCancel(t.Context())
	defer endFirst()
	streams := []<-chan HostResult{
		c.CollectStreaming(first),
		c.CollectStreaming(t.Context()),
		c.CollectStreaming(t.Context()),
	}
	conn := h.dialed()[0]
	require.Eventually(t, func() bool { return conn.lost.Load() >= 3 }, roundDeadline, 5*time.Millisecond,
		"every round should be waiting on the dropped connection")
	endFirst()

	var results []HostResult
	for _, stream := range streams {
		for r := range stream {
			results = append(results, r)
		}
	}
	require.Len(t, results, 1)
	assert.ErrorIs(t, results[0].Error, context.Canceled)
}

// A host that never finishes connecting ends the round at its timeout. When
// the dial succeeds late, a later round uses that connection.
func TestRemoteRound_SlowDial(t *testing.T) {
	for _, r := range rounds {
		t.Run(r.name, func(t *testing.T) {
			t.Parallel()
			c, h := newFakeHostCollector(t)
			answer := make(chan struct{})
			c.pool.dial = func(alias string) (*sshutil.Client, string, error) {
				select {
				case <-answer:
				case <-t.Context().Done():
					return nil, "", t.Context().Err()
				}
				return h.dial(alias)
			}

			results := collect(t, r, c, 100*time.Millisecond)
			require.Len(t, results, 1)
			require.ErrorIs(t, results[0].Error, context.DeadlineExceeded)
			assert.Contains(t, results[0].Error.Error(), "Connecting to 'box' timed out")

			close(answer)
			require.Eventually(t, func() bool { return c.pool.GetConnectedVia("box") != "" },
				roundDeadline, 5*time.Millisecond, "the late connection never reached the pool")
			requireCollected(t, collect(t, r, c, roundDeadline))
			assert.Len(t, h.dialed(), 1)
		})
	}
}

// A round closes only the connection it used, never one opened since.
func TestPool_CloseClientLeavesALaterConnection(t *testing.T) {
	t.Parallel()
	c, h := newFakeHostCollector(t)

	stale, err := c.pool.Get(t.Context(), "box")
	require.NoError(t, err)
	assert.True(t, c.pool.CloseClient("box", stale))

	fresh, err := c.pool.Get(t.Context(), "box")
	require.NoError(t, err)
	assert.False(t, c.pool.CloseClient("box", stale), "already out of the pool")

	conns := h.dialed()
	require.Len(t, conns, 2)
	assert.True(t, conns[0].closed.Load())
	assert.False(t, conns[1].closed.Load())
	pooled, err := c.pool.Get(t.Context(), "box")
	require.NoError(t, err)
	assert.Same(t, fresh, pooled)
	assert.Equal(t, PlatformLinux, c.pool.Platform("box", pooled))
}

// Rounds that need a connection while one is being dialed wait for that dial
// instead of starting their own. Each gives up when its own context ends.
func TestPool_OneDialPerHostAtATime(t *testing.T) {
	t.Parallel()
	c, h := newFakeHostCollector(t)
	answer := make(chan struct{})
	var dials atomic.Int32
	c.pool.dial = func(alias string) (*sshutil.Client, string, error) {
		dials.Add(1)
		select {
		case <-answer:
		case <-t.Context().Done():
			return nil, "", t.Context().Err()
		}
		return h.dial(alias)
	}

	for range 3 {
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		_, err := c.pool.Get(ctx, "box")
		cancel()
		require.ErrorIs(t, err, context.DeadlineExceeded)
	}

	clients := make(chan *sshutil.Client, 2)
	for range 2 {
		go func() {
			client, err := c.pool.Get(t.Context(), "box")
			assert.NoError(t, err)
			clients <- client
		}()
	}
	close(answer)
	first, second := <-clients, <-clients
	require.NotNil(t, first)
	assert.Same(t, first, second)
	assert.Equal(t, int32(1), dials.Load())
}

// A failed dial reaches the rounds waiting on it, and the next one dials again.
func TestPool_DialsAgainAfterAFailure(t *testing.T) {
	t.Parallel()
	c, h := newFakeHostCollector(t)
	refused := errors.New("connection refused")
	c.pool.dial = func(string) (*sshutil.Client, string, error) { return nil, "", refused }
	_, err := c.pool.Get(t.Context(), "box")
	require.ErrorIs(t, err, refused)

	c.pool.dial = h.dial
	_, err = c.pool.Get(t.Context(), "box")
	assert.NoError(t, err)
}

// A second connection for a host never leaks and never replaces the pooled
// one, which another round may be using.
func TestPool_StoreConnectionKeepsThePooledOne(t *testing.T) {
	t.Parallel()
	c, h := newFakeHostCollector(t)
	pooled, err := c.pool.Get(t.Context(), "box")
	require.NoError(t, err)

	assert.Same(t, pooled, c.pool.storeConnection("box", pooled, "via-box"))
	assert.False(t, h.dialed()[0].closed.Load(), "storing the same connection again leaves it open")

	extra, via, err := h.dial("box")
	require.NoError(t, err)
	assert.Same(t, pooled, c.pool.storeConnection("box", extra, via))
	assert.False(t, h.dialed()[0].closed.Load())
	assert.True(t, h.dialed()[1].closed.Load())
}
