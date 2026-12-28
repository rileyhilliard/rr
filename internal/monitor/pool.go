package monitor

import (
	"context"
	stderrors "errors"
	"fmt"
	"sync"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/pkg/sshutil"
)

// errPoolClosed is a connection asked for, or dialed, after Pool.Close.
var errPoolClosed = stderrors.New("the monitor's connection pool is closed")

// Pool manages a pool of SSH connections for reuse between refresh cycles.
// It keeps connections alive to avoid the overhead of reconnecting on each metrics collection.
type Pool struct {
	mu          sync.Mutex
	connections map[string]*poolEntry
	dials       map[string]*pendingDial // the dial in progress for each alias
	hosts       map[string]config.Host
	timeout     time.Duration
	closed      bool // set by Close; nothing is dialed or stored after it

	// dial connects to a host and returns the SSH address that answered.
	// Tests swap it for an in-process server.
	dial func(alias string) (*sshutil.Client, string, error)
}

// poolEntry holds a connection and its metadata.
type poolEntry struct {
	client       *sshutil.Client
	platform     Platform
	lastUsed     time.Time
	lastReply    time.Time // when the host last connected or finished a round's metrics command
	connectedVia string    // SSH alias that successfully connected (e.g., "m4-tailscale")

	failureReported bool // a round has reported this connection failing since lastReply
}

// pendingDial is a dial in progress. client and err are set before done closes.
type pendingDial struct {
	done     chan struct{}
	client   *sshutil.Client
	err      error
	reported bool // a round has reported this dial's failure; guarded by Pool.mu
}

// NewPool creates a new SSH connection pool with host configurations.
func NewPool(hosts map[string]config.Host, timeout time.Duration) *Pool {
	if timeout == 0 {
		timeout = 10 * time.Second
	}
	p := &Pool{
		connections: make(map[string]*poolEntry),
		dials:       make(map[string]*pendingDial),
		hosts:       hosts,
		timeout:     timeout,
	}
	p.dial = p.dialHost
	return p
}

// Get retrieves an existing connection for the given alias, or creates a new one.
// Connections are reused without preemptive health checks - if a connection has died,
// the caller will get an error when they try to use it and should call CloseClient() to
// remove it from the pool, then retry.
//
// Rounds overlap, so only one dial per alias runs at a time and every round
// that needs it waits for its result. When ctx ends first, Get returns without
// that result. The dial runs on, and a connection it still makes goes to the
// pool for a later round.
//
// A dial that fails, or outlasts the rounds waiting for it, is one failure: the
// first round to give up gets the reason and the others get errAlreadyReported.
func (p *Pool) Get(ctx context.Context, alias string) (*sshutil.Client, error) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, errPoolClosed
	}
	if entry, ok := p.connections[alias]; ok && entry.client != nil {
		entry.lastUsed = time.Now()
		p.mu.Unlock()
		return entry.client, nil
	}
	pending, dialing := p.dials[alias]
	if !dialing {
		pending = &pendingDial{done: make(chan struct{})}
		p.dials[alias] = pending
		go p.runDial(alias, pending)
	}
	p.mu.Unlock()

	select {
	case <-ctx.Done():
		return nil, p.dialFailure(pending, endedError(ctx, fmt.Sprintf("Connecting to '%s' timed out", alias)))
	case <-pending.done:
		if pending.err != nil {
			return nil, p.dialFailure(pending, pending.err)
		}
		return pending.client, nil
	}
}

// dialFailure returns err for the first round that gives up on pending, and
// err marked as errAlreadyReported for the rest.
func (p *Pool) dialFailure(pending *pendingDial, err error) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if pending.reported {
		return fmt.Errorf("%w: %w", errAlreadyReported, err)
	}
	pending.reported = true
	return err
}

// runDial dials alias, pools the connection and hands the result to every
// round waiting on pending.
func (p *Pool) runDial(alias string, pending *pendingDial) {
	client, sshAddr, err := p.dial(alias)
	if err == nil {
		client, err = p.storeConnection(alias, client, sshAddr)
	}
	pending.client, pending.err = client, err

	// The connection is pooled by now, so a round that finds no dial in
	// progress finds the connection instead of dialing again.
	p.mu.Lock()
	delete(p.dials, alias)
	p.mu.Unlock()
	close(pending.done)
}

// dialHost connects to a host and returns the SSH address that answered.
// The alias is looked up in the hosts config to get the actual SSH addresses to try.
// Multiple SSH addresses are tried in parallel - the first to connect wins, but
// earlier addresses in the list are preferred if they connect within a short window.
func (p *Pool) dialHost(alias string) (*sshutil.Client, string, error) {
	hostCfg, ok := p.hosts[alias]
	if !ok || len(hostCfg.SSH) == 0 {
		// Fall back to using alias directly (for backwards compatibility or simple configs)
		client, err := sshutil.Dial(alias, p.timeout)
		return client, alias, err
	}

	// Single address - no need for parallel logic
	if len(hostCfg.SSH) == 1 {
		client, err := sshutil.Dial(hostCfg.SSH[0], p.timeout)
		return client, hostCfg.SSH[0], err
	}

	// Multiple addresses - try in parallel, prefer earlier ones
	return p.dialParallel(alias, hostCfg.SSH)
}

// dialParallel tries multiple SSH addresses concurrently.
// It prefers earlier addresses in the list (e.g., LAN over VPN) but won't block
// waiting for them if a later address connects first. If a preferred address
// connects within the grace window of a less-preferred one, the preferred one
// wins. The race itself lives in host.DialAliases. No event handler is
// passed - the monitor doesn't need per-alias connection events. When every
// address fails, the error aggregates all failures with an actionable
// suggestion.
func (p *Pool) dialParallel(alias string, addresses []string) (*sshutil.Client, string, error) {
	result, err := host.DialAliases(alias, addresses, host.DialOptions{
		Timeout: p.timeout,
	})
	if err != nil {
		return nil, "", err
	}
	return result.Client, result.Alias, nil
}

// storeConnection adds a new connection to the pool and returns the pooled
// one. If the alias already has another connection, that one stays, because a
// round may be using it. A connection that isn't pooled is closed, or it would
// leak: the new one in that case, or any that arrives after Close.
func (p *Pool) storeConnection(alias string, client *sshutil.Client, sshAddr string) (*sshutil.Client, error) {
	pooled, err := p.addConnection(alias, client, sshAddr)
	if pooled != client {
		_ = client.Close()
	}
	return pooled, err
}

// addConnection puts client in the pool unless the alias already has a
// connection, and returns the one that's pooled. A closed pool takes none.
func (p *Pool) addConnection(alias string, client *sshutil.Client, sshAddr string) (*sshutil.Client, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil, errPoolClosed
	}
	if entry, ok := p.connections[alias]; ok && entry.client != nil {
		return entry.client, nil
	}
	now := time.Now()
	p.connections[alias] = &poolEntry{
		client:       client,
		lastUsed:     now,
		lastReply:    now,
		connectedVia: sshAddr,
	}
	return client, nil
}

// markReply records that the host just finished a round's metrics command on
// client.
func (p *Pool) markReply(alias string, client *sshutil.Client) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if entry, ok := p.connections[alias]; ok && entry.client == client {
		entry.lastReply = time.Now()
		entry.failureReported = false
	}
}

// claimFailure reports whether a round that timed out on client, or lost it, is
// the one to report that. Only the first since the host last replied is: the
// later ones, and any on a connection already closed, are the same failure.
func (p *Pool) claimFailure(alias string, client *sshutil.Client) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	entry, ok := p.connections[alias]
	if !ok || entry.client != client || entry.failureReported {
		return false
	}
	entry.failureReported = true
	return true
}

// repliedSince reports whether client is still pooled and has connected or
// finished a round's metrics command after t.
func (p *Pool) repliedSince(alias string, client *sshutil.Client, t time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	entry, ok := p.connections[alias]
	return ok && entry.client == client && entry.lastReply.After(t)
}

// Platform returns the platform of the host client is connected to. It's
// detected once per connection and cached. Detection blocks until the host
// answers or client is closed.
func (p *Pool) Platform(alias string, client *sshutil.Client) Platform {
	if platform := p.cachedPlatform(alias, client); platform != "" && platform != PlatformUnknown {
		return platform
	}

	detected, err := p.detectPlatform(client)
	if err != nil {
		// Continue with unknown platform, don't fail the whole operation
		detected = PlatformUnknown
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if entry, ok := p.connections[alias]; ok && entry.client == client {
		entry.platform = detected
	}
	return detected
}

// cachedPlatform returns the platform already detected on client, or "" when
// there is none, including when client has left the pool.
func (p *Pool) cachedPlatform(alias string, client *sshutil.Client) Platform {
	p.mu.Lock()
	defer p.mu.Unlock()
	if entry, ok := p.connections[alias]; ok && entry.client == client {
		return entry.platform
	}
	return ""
}

// Close closes all connections in the pool and clears it. A dial still running
// closes its own connection when it finishes.
func (p *Pool) Close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true

	for alias, entry := range p.connections {
		if entry.client != nil {
			_ = entry.client.Close()
		}
		delete(p.connections, alias)
	}
}

// CloseClient closes client and removes it from the pool. A connection a later
// round opened for the same alias is left alone.
func (p *Pool) CloseClient(alias string, client *sshutil.Client) {
	p.mu.Lock()
	if entry, ok := p.connections[alias]; ok && entry.client == client {
		delete(p.connections, alias)
	}
	p.mu.Unlock()

	// Closing a proxied connection waits for the proxy to exit, so it's done
	// without holding up the other hosts.
	_ = client.Close()
}

// GetConnectedVia returns the SSH alias that was used to connect to the given host.
// Returns empty string if no connection exists for this alias.
func (p *Pool) GetConnectedVia(alias string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if entry, ok := p.connections[alias]; ok {
		return entry.connectedVia
	}
	return ""
}

// detectPlatform runs uname to determine the OS type.
func (p *Pool) detectPlatform(client *sshutil.Client) (Platform, error) {
	// Use embedded ssh.Client's NewSession directly for full session capabilities
	session, err := client.Client.NewSession()
	if err != nil {
		return PlatformUnknown, err
	}
	defer session.Close()

	output, err := session.Output(PlatformDetectCommand())
	if err != nil {
		return PlatformUnknown, err
	}

	// Trim whitespace from output
	result := string(output)
	for len(result) > 0 && (result[len(result)-1] == '\n' || result[len(result)-1] == '\r') {
		result = result[:len(result)-1]
	}

	return ParsePlatform(result), nil
}
