package monitor

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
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

// byteStream is one direction of an in-memory connection. Its buffer never
// fills, because SSH has both sides write before they read.
type byteStream struct {
	mu     sync.Mutex
	ready  *sync.Cond
	data   bytes.Buffer
	closed bool
}

func newByteStream() *byteStream {
	s := &byteStream{}
	s.ready = sync.NewCond(&s.mu)
	return s
}

func (s *byteStream) Read(b []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for s.data.Len() == 0 && !s.closed {
		s.ready.Wait()
	}
	return s.data.Read(b) // io.EOF once closed and drained
}

func (s *byteStream) Write(b []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return 0, io.ErrClosedPipe
	}
	defer s.ready.Broadcast()
	return s.data.Write(b)
}

func (s *byteStream) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	s.ready.Broadcast()
}

// memoryConn is one end of an in-memory connection. Unlike a socket, waiting
// on it lets the fake clock of a synctest bubble advance.
type memoryConn struct {
	net.Conn // an unused net.Pipe end, for the addresses and deadlines
	in, out  *byteStream
}

func newMemoryConns() (client, server net.Conn) {
	clientEnd, serverEnd := net.Pipe()
	toServer, toClient := newByteStream(), newByteStream()
	return &memoryConn{clientEnd, toClient, toServer}, &memoryConn{serverEnd, toServer, toClient}
}

func (c *memoryConn) Read(b []byte) (int, error)  { return c.in.Read(b) }
func (c *memoryConn) Write(b []byte) (int, error) { return c.out.Write(b) }

func (c *memoryConn) Close() error {
	c.in.close()
	c.out.close()
	return c.Conn.Close()
}

// droppableConn is a connection whose traffic can be dropped silently, as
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
	config      *ssh.ServerConfig
	metricsTime time.Duration // how long the metrics command takes

	refuse atomic.Bool   // refuse new sessions, as sshd does at MaxSessions
	fail   atomic.Bool   // the metrics command exits 1
	hold   atomic.Int32  // how many more metrics commands never finish
	held   atomic.Int32  // metrics commands that are being held
	ended  chan struct{} // gets a value when a held command's session ends

	mu          sync.Mutex
	conns       []*droppableConn // the client side of every connection dialed
	serverConns []net.Conn       // the server side of the same
	dropOn      string           // drop all traffic on the next command containing this
}

func startFakeHost(t *testing.T) *fakeHost {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	signer, err := ssh.NewSignerFromKey(key)
	require.NoError(t, err)
	serverConfig := &ssh.ServerConfig{NoClientAuth: true}
	serverConfig.AddHostKey(signer)

	h := &fakeHost{config: serverConfig, ended: make(chan struct{}, 8)}
	t.Cleanup(func() {
		for _, conn := range h.dialed() {
			conn.Close()
		}
	})
	return h
}

func (h *fakeHost) serve(conn net.Conn) {
	defer conn.Close()
	h.mu.Lock()
	h.serverConns = append(h.serverConns, conn)
	h.mu.Unlock()
	_, channels, requests, err := ssh.NewServerConn(conn, h.config)
	if err != nil {
		return
	}
	go ssh.DiscardRequests(requests)
	for newChannel := range channels {
		if h.refuse.Load() {
			_ = newChannel.Reject(ssh.Prohibited, "open failed")
			continue
		}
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
		isMetrics := strings.Contains(exec.Command, selfProcessMarker)
		if isMetrics && h.hold.Add(-1) >= 0 {
			h.held.Add(1)
			ssh.DiscardRequests(requests) // returns once the session ends
			h.ended <- struct{}{}
			return
		}
		if isMetrics {
			time.Sleep(h.metricsTime)
		}
		var status uint32
		if isMetrics && h.fail.Load() {
			status = 1
		}
		_, _ = channel.Write([]byte(fakeHostOutput(exec.Command)))
		_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{status}))
		return
	}
}

// hangUp closes the server's side of every connection.
func (h *fakeHost) hangUp() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, conn := range h.serverConns {
		conn.Close()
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
	clientEnd, serverEnd := newMemoryConns()
	go h.serve(serverEnd)
	conn := &droppableConn{Conn: clientEnd}
	h.mu.Lock()
	h.conns = append(h.conns, conn)
	h.mu.Unlock()

	sshConn, channels, requests, err := ssh.NewClientConn(conn, alias, &ssh.ClientConfig{
		User:            "test",
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
	})
	if err != nil {
		conn.Close()
		return nil, "", err
	}
	return &sshutil.Client{Client: ssh.NewClient(sshConn, channels, requests), Host: alias, Address: alias}, "via-" + alias, nil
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

	results := drain(streams)
	require.Len(t, results, 1)
	assert.ErrorIs(t, results[0].Error, context.Canceled)
}

// startRounds starts n overlapping dashboard rounds.
func startRounds(ctx context.Context, c *Collector, n int) []<-chan HostResult {
	streams := make([]<-chan HostResult, n)
	for i := range streams {
		streams[i] = c.CollectStreaming(ctx)
	}
	return streams
}

func drain(streams []<-chan HostResult) []HostResult {
	var results []HostResult
	for _, stream := range streams {
		for r := range stream {
			results = append(results, r)
		}
	}
	return results
}

// The host closing the connection under several waiting rounds is one failure,
// reported with what SSH said, and the next round reconnects.
func TestCollectStreaming_ClosedConnectionIsReportedOnce(t *testing.T) {
	t.Parallel()
	c, h := newFakeHostCollector(t)
	requireCollected(t, collect(t, rounds[0], c, roundDeadline))

	h.hold.Store(3)
	streams := startRounds(t.Context(), c, 3)
	require.Eventually(t, func() bool { return h.held.Load() == 3 }, roundDeadline, 5*time.Millisecond,
		"every round should be waiting on its metrics command")
	h.hangUp()

	results := drain(streams)
	require.Len(t, results, 1)
	var lost *ssh.ExitMissingError
	require.ErrorAs(t, results[0].Error, &lost)

	requireCollected(t, collect(t, rounds[0], c, roundDeadline))
	assert.Len(t, h.dialed(), 2, "one reconnect")
}

// A metrics command that fails is the host's answer, so the connection stays.
func TestRemoteRound_FailedCommandKeepsTheConnection(t *testing.T) {
	for _, r := range rounds {
		t.Run(r.name, func(t *testing.T) {
			t.Parallel()
			c, h := newFakeHostCollector(t)
			h.fail.Store(true)

			results := collect(t, r, c, roundDeadline)
			require.Len(t, results, 1)
			var exitErr *ssh.ExitError
			require.ErrorAs(t, results[0].Error, &exitErr)
			assert.Equal(t, 1, exitErr.ExitStatus())
			assert.Nil(t, results[0].Metrics)

			h.fail.Store(false)
			requireCollected(t, collect(t, r, c, roundDeadline))
			assert.Len(t, h.dialed(), 1)
		})
	}
}

// A host at its session limit refuses this round's session. The connection
// still works for the rounds that got one, so it stays.
func TestRemoteRound_RefusedSessionKeepsTheConnection(t *testing.T) {
	for _, r := range rounds {
		t.Run(r.name, func(t *testing.T) {
			t.Parallel()
			c, h := newFakeHostCollector(t)
			requireCollected(t, collect(t, r, c, roundDeadline))

			h.refuse.Store(true)
			results := collect(t, r, c, roundDeadline)
			require.Len(t, results, 1)
			var refused *ssh.OpenChannelError
			require.ErrorAs(t, results[0].Error, &refused)

			h.refuse.Store(false)
			requireCollected(t, collect(t, r, c, roundDeadline))
			assert.Len(t, h.dialed(), 1)
		})
	}
}

// Commands that hang can hold every session a connection may have. When the
// host refuses more and no round has finished for a whole timeout, the next
// round gets a new connection.
func TestRemoteRound_RefusedSessionReconnectsWhenNothingFinishes(t *testing.T) {
	t.Parallel()
	c, h := newFakeHostCollector(t)
	requireCollected(t, collect(t, rounds[0], c, roundDeadline))
	c.pool.mu.Lock()
	c.pool.connections["box"].lastReply = time.Now().Add(-2 * c.timeout)
	c.pool.mu.Unlock()

	h.refuse.Store(true)
	results := collect(t, rounds[0], c, roundDeadline)
	require.Len(t, results, 1)
	var refused *ssh.OpenChannelError
	require.ErrorAs(t, results[0].Error, &refused)

	h.refuse.Store(false)
	requireCollected(t, collect(t, rounds[0], c, roundDeadline))
	assert.Len(t, h.dialed(), 2)
}

// A round whose command hangs ends alone when a later round has completed on
// the same connection: its session closes and the connection stays.
func TestCollectStreaming_SlowRoundLeavesAWorkingConnection(t *testing.T) {
	t.Parallel()
	c, h := newFakeHostCollector(t)

	h.hold.Store(1)
	slow, endSlow := context.WithCancel(t.Context())
	defer endSlow()
	streams := startRounds(slow, c, 1)
	require.Eventually(t, func() bool { return h.held.Load() == 1 }, roundDeadline, 5*time.Millisecond)
	requireCollected(t, collect(t, rounds[0], c, roundDeadline))
	endSlow()

	results := drain(streams)
	require.Len(t, results, 1)
	require.ErrorIs(t, results[0].Error, context.Canceled)
	select {
	case <-h.ended:
	case <-time.After(roundDeadline):
		require.FailNow(t, "the slow round's session was left open")
	}
	requireCollected(t, collect(t, rounds[0], c, roundDeadline))
	conns := h.dialed()
	require.Len(t, conns, 1)
	assert.False(t, conns[0].closed.Load())
}

// On a Mac the metrics command outlasts the refresh interval, so rounds are
// always waiting when traffic drops, some from before the last reply. The drop
// is still one failure, or it would put the host in its 30s backoff. The second
// timeout in a row closes the connection. Runs on a fake clock.
func TestCollectStreaming_DropBehindAReplyIsReportedOnce(t *testing.T) {
	t.Run("silent", func(t *testing.T) { testDropBehindAReply(t, 0) })
	t.Run("reset after the first timeout", func(t *testing.T) { testDropBehindAReply(t, 9500*time.Millisecond) })
}

// testDropBehindAReply runs the scenario, with the host closing its side at
// resetAt unless that's zero.
func testDropBehindAReply(t *testing.T, resetAt time.Duration) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		c, h := newFakeHostCollector(t)
		c.SetTimeout(8 * time.Second)
		h.metricsTime = 2200 * time.Millisecond
		var streams []<-chan HostResult
		// tick starts a round every second, as the dashboard does.
		tick := func(n int) {
			for range n {
				streams = append(streams, c.CollectStreaming(t.Context()))
				time.Sleep(time.Second)
			}
		}

		time.AfterFunc(2500*time.Millisecond, h.dropTraffic) // the first round replied at 2.2s
		if resetAt > 0 {
			time.AfterFunc(resetAt, h.hangUp)
		}
		tick(10)
		time.Sleep(500 * time.Millisecond)
		// The second and third rounds timed out at 9s and 10s.
		assert.True(t, h.dialed()[0].closed.Load(), "still waiting on the dropped connection at 10.5s")
		tick(3)

		var failures []error
		for _, r := range drain(streams) {
			if r.Error != nil {
				failures = append(failures, r.Error)
			}
		}
		require.Len(t, failures, 1)
		require.ErrorIs(t, failures[0], context.DeadlineExceeded)
		assert.Len(t, h.dialed(), 2, "one reconnect")
		results := drain(startRounds(t.Context(), c, 1))
		require.Len(t, results, 1)
		assert.NoError(t, results[0].Error)
	})
}

// Slow rounds with a reply between them are separate failures on a connection
// that works. Runs on a fake clock.
func TestCollectStreaming_SlowRoundsEachReport(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, h := newFakeHostCollector(t)
		c.SetTimeout(8 * time.Second)

		for range 2 {
			h.hold.Store(1)
			slow := startRounds(t.Context(), c, 1)
			time.Sleep(time.Second)
			finished := drain(startRounds(t.Context(), c, 1))
			require.Len(t, finished, 1)
			require.NoError(t, finished[0].Error)

			results := drain(slow)
			require.Len(t, results, 1)
			require.ErrorIs(t, results[0].Error, context.DeadlineExceeded)
		}
		require.Len(t, h.dialed(), 1)
		assert.False(t, h.dialed()[0].closed.Load())
	})
}

// Rounds that wait on the same dial report its failure once, or one slow dial
// would put the host in its 30s backoff. Runs on a fake clock.
func TestCollectStreaming_FailedDialIsReportedOnce(t *testing.T) {
	refused := errors.New("connection refused")
	tests := []struct {
		name    string
		dial    time.Duration // how long the dial takes to fail
		wantErr error
	}{
		{name: "the dial fails", dial: 3 * time.Second, wantErr: refused},
		{name: "the rounds time out first", dial: 20 * time.Second, wantErr: context.DeadlineExceeded},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := NewCollector(map[string]config.Host{"box": {SSH: []string{"box"}}})
				c.SetTimeout(8 * time.Second)
				defer time.Sleep(time.Minute) // every dial has to end before the fake clock stops
				c.pool.dial = func(string) (*sshutil.Client, string, error) {
					time.Sleep(tt.dial)
					return nil, "", refused
				}
				// startOverlapping starts three rounds a second apart.
				startOverlapping := func() []<-chan HostResult {
					var streams []<-chan HostResult
					for range 3 {
						streams = append(streams, c.CollectStreaming(t.Context()))
						time.Sleep(time.Second)
					}
					return streams
				}

				results := drain(startOverlapping())
				require.Len(t, results, 1)
				require.ErrorIs(t, results[0].Error, tt.wantErr)

				time.Sleep(tt.dial)
				assert.Len(t, drain(startOverlapping()), 1, "the next dial's failure is reported too")
			})
		})
	}
}

// A dial that finishes after the pool is closed doesn't leave a connection
// open, and a closed pool doesn't dial.
func TestPool_ClosedDuringADial(t *testing.T) {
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
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	_, err := c.pool.Get(ctx, "box")
	require.ErrorIs(t, err, context.DeadlineExceeded)

	c.pool.Close()
	close(answer)

	require.Eventually(t, func() bool {
		conns := h.dialed()
		return len(conns) == 1 && conns[0].closed.Load()
	}, 3*time.Second, 5*time.Millisecond, "the late connection stays open")
	_, err = c.pool.Get(t.Context(), "box")
	require.ErrorContains(t, err, "pool is closed")
	assert.Equal(t, int32(1), dials.Load())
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
	c.pool.CloseClient("box", stale)

	fresh, err := c.pool.Get(t.Context(), "box")
	require.NoError(t, err)
	c.pool.CloseClient("box", stale)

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

	stored, err := c.pool.storeConnection("box", pooled, "via-box")
	require.NoError(t, err)
	assert.Same(t, pooled, stored)
	assert.False(t, h.dialed()[0].closed.Load(), "storing the same connection again leaves it open")

	extra, via, err := h.dial("box")
	require.NoError(t, err)
	stored, err = c.pool.storeConnection("box", extra, via)
	require.NoError(t, err)
	assert.Same(t, pooled, stored)
	assert.False(t, h.dialed()[0].closed.Load())
	assert.True(t, h.dialed()[1].closed.Load())
}

// Pool.dial sets the hook. Without an answer the login limit takes the host
// for one that hangs, and refuses the next commands on it.
func TestCollect_ReportsThatTheHostAnswered(t *testing.T) {
	c, h := newFakeHostCollector(t)
	h.fail.Store(true) // even when the metrics fail
	var answers, unanswered atomic.Int32
	c.pool.dial = func(alias string) (*sshutil.Client, string, error) {
		client, via, err := h.dial(alias)
		if err == nil {
			client.OnFirstAnswer(func() { answers.Add(1) }, func() { unanswered.Add(1) })
		}
		return client, via, err
	}
	for range 2 {
		<-startRounds(t.Context(), c, 1)[0]
	}
	c.Close()
	assert.EqualValues(t, 1, answers.Load())
	assert.Zero(t, unanswered.Load())
}
