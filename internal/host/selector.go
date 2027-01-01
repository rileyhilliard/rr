package host

import (
	"context"
	stderrors "errors"
	"fmt"
	"os"
	"sort"
	"sync"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/util"
	"github.com/rileyhilliard/rr/pkg/sshutil"
)

// ConnectionEvent represents an event during connection attempts.
type ConnectionEvent struct {
	Type    ConnectionEventType
	Alias   string
	Message string
	Error   error
	Latency time.Duration
	// Reason says why execution went local (one of the LocalReason
	// constants). Set only on EventLocalFallback.
	Reason string
	// Host names the connection a fallback runs on: the local host's name,
	// or "local" for bare local execution. Set only on EventLocalFallback.
	Host string
}

// Reasons a run executes locally. They appear as details.reason on the
// connect event and in details.fallback on the result.
const (
	// LocalReasonFlag: the user passed --local.
	LocalReasonFlag = "local_flag"
	// LocalReasonMode: the config runs locally by design (local_fallback
	// enabled and no hosts to use).
	LocalReasonMode = "local_mode"
	// LocalReasonHostsUnreachable: no remote host could be reached and
	// local_fallback allowed running here instead.
	LocalReasonHostsUnreachable = "hosts_unreachable"
	// LocalReasonAllHostsLocked: every remote host stayed locked and
	// local_fallback allowed running here instead.
	LocalReasonAllHostsLocked = "all_hosts_locked"
)

// DescribeLocalReason returns short human-readable text for a LocalReason,
// used in pretty output like "Running locally (<text>)".
func DescribeLocalReason(reason string) string {
	switch reason {
	case LocalReasonFlag:
		return "--local"
	case LocalReasonMode:
		return "local mode, no remote hosts configured"
	case LocalReasonHostsUnreachable:
		return "all remote hosts unreachable"
	case LocalReasonAllHostsLocked:
		return "all remote hosts locked"
	default:
		return reason
	}
}

// ConnectionEventType categorizes connection events.
type ConnectionEventType int

const (
	// EventTrying indicates an alias connection attempt is starting.
	EventTrying ConnectionEventType = iota
	// EventFailed indicates an alias connection attempt failed.
	EventFailed
	// EventConnected indicates a successful connection.
	EventConnected
	// EventCacheHit indicates a cached connection was reused.
	EventCacheHit
	// EventLocalFallback indicates falling back to local execution.
	EventLocalFallback
)

// String returns a human-readable description of the event type.
func (t ConnectionEventType) String() string {
	switch t {
	case EventTrying:
		return "trying"
	case EventFailed:
		return "failed"
	case EventConnected:
		return "connected"
	case EventCacheHit:
		return "cache_hit"
	case EventLocalFallback:
		return "local_fallback"
	default:
		return "unknown"
	}
}

// EventHandler is a callback for connection events.
type EventHandler func(event ConnectionEvent)

// DefaultProbeTimeout is the default timeout for SSH connection probes.
const DefaultProbeTimeout = 5 * time.Second

// Connection represents an established SSH connection to a host, a host with
// local: true, or bare local execution when IsLocal is true.
type Connection struct {
	Name    string            // The host name from config (e.g., "gpu-box"); "local" when IsLocal
	Alias   string            // The SSH alias used to connect (e.g., "gpu-local")
	Client  sshutil.SSHClient // The active SSH client (nil when IsLocal)
	Host    config.Host       // The host configuration (empty when IsLocal)
	Latency time.Duration     // Connection latency from probe
	// IsLocal marks bare local execution: no host, no client, no lock, the
	// command run in the caller's terminal. rr uses it for --local, local
	// mode and a local fallback when the global config has no local host;
	// with one, those runs get that host's connection instead (see
	// LocalRunConnection).
	IsLocal bool
	// LocalReason says why rr put the run on this machine by itself (one of
	// the LocalReason constants). It's set on a bare local connection and on
	// a local host's connection standing in for one, and empty when the
	// host was chosen normally.
	LocalReason string

	noAnswerMu sync.Mutex
	noAnswer   error // why rr gave up on the host, once it stopped answering (see Within)
}

// InPlace reports whether commands on this connection run in the local
// project directory: bare local execution (IsLocal) or a host with local:
// true. Nothing is synced to, pulled from, or path-rewritten for such a
// connection. A local host still takes its lock; bare execution doesn't.
func (c *Connection) InPlace() bool {
	return c != nil && (c.IsLocal || c.Host.Local)
}

// Close closes the SSH connection.
func (c *Connection) Close() error {
	if c.Client != nil {
		return c.Client.Close()
	}
	return nil
}

// aliveTimeout bounds Alive's keepalive. A healthy connection answers in
// milliseconds, even over a VPN.
var aliveTimeout = 5 * time.Second

// Alive reports whether the connection is still usable. A local connection
// is always alive; a nil one never is.
//
// It sends SSH's "keepalive@openssh.com" global request instead of opening a
// session: NewSession() costs 100-200ms, while the keepalive is one packet
// exchange on the existing connection, cheap enough to call before every use.
// Connections die silently (network changes, a laptop going to sleep, remote
// restarts), and reusing a dead one fails with a confusing error.
//
// A peer that goes quiet without closing TCP never answers, and the request
// would wait until the OS gives up on the connection, which can take minutes.
// After aliveTimeout the connection counts as dead and is closed, which also
// releases the blocked request.
func (c *Connection) Alive() bool {
	if c == nil {
		return false
	}
	if c.IsLocal {
		return true
	}
	if c.Client == nil {
		return false
	}
	// wantReply=true makes the remote answer, confirming the connection works.
	reply := make(chan error, 1)
	go func() {
		_, _, err := c.Client.SendRequest("keepalive@openssh.com", true, nil)
		reply <- err
	}()
	select {
	case err := <-reply:
		return err == nil
	case <-time.After(aliveTimeout):
		_ = c.Client.Close()
		return false
	}
}

// Selector manages host selection and connection caching.
type Selector struct {
	hosts         map[string]config.Host
	hostOrder     []string // Ordered list of host names (priority order)
	timeout       time.Duration
	eventHandler  EventHandler
	localFallback bool // Whether to fall back to local execution when all hosts fail

	// The global config's local host, which a local fallback runs on; an
	// empty name when there's none (see SetLocalHost).
	localHostName string
	localHost     config.Host

	ctx context.Context // ends a dial in progress; nil means nothing does

	// Connection cache for session reuse
	mu     sync.Mutex
	cached *Connection
}

// NewSelector creates a new host selector with the given hosts configuration.
func NewSelector(hosts map[string]config.Host) *Selector {
	return &Selector{
		hosts:   hosts,
		timeout: DefaultProbeTimeout,
	}
}

// SetTimeout sets the probe timeout for connection attempts.
func (s *Selector) SetTimeout(timeout time.Duration) {
	s.timeout = timeout
}

// SetContext makes the end of ctx stop a dial, or its wait for a login turn,
// with an ErrInterrupted error. No other host or local fallback is tried then.
func (s *Selector) SetContext(ctx context.Context) {
	s.ctx = ctx
}

// SetEventHandler sets a callback for connection events.
// Events are emitted during Select to report progress.
func (s *Selector) SetEventHandler(handler EventHandler) {
	s.eventHandler = handler
}

// SetLocalFallback enables or disables local fallback mode.
// When enabled, if all remote hosts fail, Select returns a local Connection.
func (s *Selector) SetLocalFallback(enabled bool) {
	s.localFallback = enabled
}

// SetLocalHost names the global config's local host (h its config, dir
// resolved), which a local fallback then runs on instead of bare local
// execution. It needn't be among the selector's hosts: the fallback is for
// when those fail. An empty name means there's no local host.
func (s *Selector) SetLocalHost(name string, h config.Host) {
	s.localHostName = name
	s.localHost = h
}

// localRun returns the connection a local fallback runs on, for reason.
func (s *Selector) localRun(reason string) *Connection {
	return LocalRunConnection(s.localHostName, s.localHost, reason)
}

// SetHostOrder sets the priority order for host selection.
// When no preferred host is specified, hosts are tried in this order.
// If not set, hosts are tried in alphabetical order for determinism.
func (s *Selector) SetHostOrder(order []string) {
	s.hostOrder = order
}

// emit sends an event to the handler if one is configured.
func (s *Selector) emit(event ConnectionEvent) {
	if s.eventHandler != nil {
		s.eventHandler(event)
	}
}

// Select chooses and connects to a host, trying each SSH alias in order
// until one succeeds (fallback behavior).
// If preferred is specified and exists, it tries that host.
//
// Returns a cached connection if one exists for the same host.
// Emits ConnectionEvents to report progress through the event handler.
//
// The ordered fallback approach handles common scenarios:
//   - LAN IP first (fastest when on home network)
//   - VPN/Tailscale second (works from anywhere)
//   - Different machine last (backup when primary is busy/down)
//
// This design means users can run the same command from anywhere without
// manually switching hosts - rr figures out what's reachable.
func (s *Selector) Select(preferred string) (*Connection, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.selectUnlocked(preferred)
}

// Close closes any cached connection.
func (s *Selector) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.cached != nil {
		err := s.cached.Close()
		s.cached = nil
		return err
	}
	return nil
}

// GetCached returns the currently cached connection, if any.
func (s *Selector) GetCached() *Connection {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cached
}

// resolveHost determines which host to use based on the preferred name.
func (s *Selector) resolveHost(preferred string) (string, config.Host, error) {
	if len(s.hosts) == 0 {
		return "", config.Host{}, errors.New(errors.ErrConfig,
			"No hosts set up yet",
			"You need at least one remote machine. Add one under 'hosts:' in .rr.yaml or run 'rr init'.")
	}

	// If preferred is specified, use that
	if preferred != "" {
		host, ok := s.hosts[preferred]
		if !ok {
			return "", config.Host{}, errors.New(errors.ErrHostNotFound,
				fmt.Sprintf("Host '%s' doesn't exist", preferred),
				fmt.Sprintf("Did you mean one of these? %s", s.hostNames()))
		}
		return preferred, host, nil
	}

	// Use priority order (hostOrder if set, otherwise alphabetical)
	names := s.orderedHostNames()
	firstName := names[0]
	return firstName, s.hosts[firstName], nil
}

// trySSHAliases attempts to connect using the host's SSH aliases.
// DialAliases gives each address a head start before trying the next one.
// Returns the winning connection, or an aggregated error if all fail.
func (s *Selector) trySSHAliases(hostName string, host config.Host) (*Connection, error) {
	result, err := DialAliases(hostName, host.SSH, DialOptions{
		Context: s.ctx,
		Timeout: s.timeout,
		Slots:   host.SlotCount(),
		OnEvent: s.eventHandler,
	})
	if err != nil {
		// The dial can't give this advice itself: some callers use a fixed
		// timeout, while this one is the user's probe_timeout.
		var structured *errors.Error
		if stderrors.Is(err, os.ErrDeadlineExceeded) && stderrors.As(err, &structured) {
			structured.Suggestion += "\nIf the host is only slow, raise probe_timeout under defaults in ~/.rr/config.yaml."
		}
		return nil, err
	}

	return &Connection{
		Name:    hostName,
		Alias:   result.Alias,
		Client:  result.Client,
		Host:    host,
		Latency: result.Latency,
	}, nil
}

// orderedHostNames returns host names in priority order.
// Uses hostOrder if set, otherwise alphabetical order for determinism.
// Only includes hosts that exist in the hosts map.
// NOTE: Caller must hold the mutex if needed.
func (s *Selector) orderedHostNames() []string {
	if len(s.hostOrder) > 0 {
		names := make([]string, 0, len(s.hostOrder))
		for _, name := range s.hostOrder {
			if _, ok := s.hosts[name]; ok {
				names = append(names, name)
			}
		}
		return names
	}

	// Fallback: alphabetical order
	names := make([]string, 0, len(s.hosts))
	for name := range s.hosts {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// hostNames returns a comma-separated list of configured host names.
func (s *Selector) hostNames() string {
	return util.JoinOrNone(s.orderedHostNames())
}

// formatFailedAliases returns a comma-separated list of failed aliases.
func formatFailedAliases(aliases []string) string {
	return util.JoinOrNone(aliases)
}

// SelectByTag selects a host that has the specified tag.
// It filters the configured hosts to those containing the tag, then performs
// normal selection from the filtered set. If no hosts match the tag, returns an error.
func (s *Selector) SelectByTag(tag string) (*Connection, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Filter hosts to those with the matching tag
	matchingHosts := make(map[string]config.Host)
	for name := range s.hosts {
		if hasTag(s.hosts[name].Tags, tag) {
			matchingHosts[name] = s.hosts[name]
		}
	}

	if len(matchingHosts) == 0 {
		availableTags := s.collectTags()
		hint := "Add tags to your hosts in ~/.rr/config.yaml."
		if len(availableTags) > 0 {
			hint = fmt.Sprintf("Available tags: %s", formatTags(availableTags))
		}
		return nil, errors.New(errors.ErrConfig,
			fmt.Sprintf("No hosts have the '%s' tag", tag),
			hint)
	}

	// Create a temporary selector with filtered hosts
	filteredSelector := &Selector{
		ctx:           s.ctx,
		hosts:         matchingHosts,
		hostOrder:     s.hostOrder,
		timeout:       s.timeout,
		eventHandler:  s.eventHandler,
		localFallback: s.localFallback,
		localHostName: s.localHostName,
		localHost:     s.localHost,
	}

	// Use Select logic without preferred host (will use first available from filtered set)
	conn, err := filteredSelector.selectUnlocked("")
	if err != nil {
		return nil, err
	}

	// Cache the connection in the original selector
	s.cached = conn
	return conn, nil
}

// selectUnlocked performs selection without locking (called when lock is already held).
//
// The caching strategy is intentional:
//   - Reuse connections within a session to avoid repeated SSH handshakes
//   - But verify the connection is still alive (networks change, machines restart)
//   - Clear cache when switching hosts so we don't accidentally reuse wrong connection
//
// The local fallback (when enabled) lets users work offline or when all remotes are down.
// It's opt-in because most users want to know if their remote is unreachable.
func (s *Selector) selectUnlocked(preferred string) (*Connection, error) {
	// If no hosts configured and local fallback is enabled, go straight to local
	if len(s.hosts) == 0 && s.localFallback {
		// Check for cached local connection
		if s.cached != nil && s.cached.LocalReason != "" {
			s.emit(ConnectionEvent{
				Type:    EventCacheHit,
				Alias:   s.cached.Alias,
				Message: "reusing local execution",
			})
			return s.cached, nil
		}

		localConn := s.localRun(LocalReasonMode)
		s.emit(ConnectionEvent{
			Type:    EventLocalFallback,
			Alias:   localConn.Alias,
			Host:    localConn.Name,
			Message: "No remote hosts configured, using local execution",
			Reason:  LocalReasonMode,
		})
		s.cached = localConn
		return localConn, nil
	}

	// If we have a cached connection for the preferred host, return it
	if s.cached != nil {
		// Local fallback connections are reused regardless of preferred host
		if preferred == "" || s.cached.Name == preferred || s.cached.LocalReason != "" {
			// Verify connection is still alive
			if s.cached.Alive() {
				s.emit(ConnectionEvent{
					Type:    EventCacheHit,
					Alias:   s.cached.Alias,
					Message: fmt.Sprintf("reusing cached connection to %s", s.cached.Alias),
				})
				return s.cached, nil
			}
			// Connection is dead, clear cache
			s.cached.Close()
			s.cached = nil
		} else {
			// Different host requested, close existing connection
			s.cached.Close()
			s.cached = nil
		}
	}

	// Determine which host to try
	hostName, host, err := s.resolveHost(preferred)
	if err != nil {
		return nil, err
	}

	if host.Local {
		conn := NewLocalHostConnection(hostName, host)
		s.emit(ConnectionEvent{Type: EventConnected, Alias: conn.Alias, Message: "running on this machine"})
		s.cached = conn
		return conn, nil
	}

	if len(host.SSH) == 0 {
		return nil, errors.New(errors.ErrConfig,
			fmt.Sprintf("Host '%s' needs at least one SSH connection", hostName),
			"Add something like 'user@hostname' under the 'ssh:' section for this host.")
	}

	// Try each SSH alias in order (fallback chain)
	conn, err := s.trySSHAliases(hostName, host)
	if err == nil {
		s.cached = conn
		return conn, nil
	}
	if errors.IsCode(err, errors.ErrInterrupted) {
		return nil, err
	}

	// All remote hosts failed - check if local fallback is enabled
	if s.localFallback {
		// Not the unreachable host's config: its setup_commands, env and
		// require are for that machine, not this one.
		localConn := s.localRun(LocalReasonHostsUnreachable)
		s.emit(ConnectionEvent{
			Type:    EventLocalFallback,
			Alias:   localConn.Alias,
			Host:    localConn.Name,
			Message: "All remote hosts unreachable, falling back to local execution",
			Reason:  LocalReasonHostsUnreachable,
		})
		s.cached = localConn
		return localConn, nil
	}

	// Add suggestion about local_fallback to the error from trySSHAliases
	if rrErr, ok := err.(*errors.Error); ok {
		// On its own line: the suggestion can end in a command to copy.
		if rrErr.Suggestion != "" {
			rrErr.Suggestion += "\n"
		}
		rrErr.Suggestion += "You can also set 'local_fallback: true' in .rr.yaml to run locally when remotes are down."
		return nil, rrErr
	}
	return nil, err
}

// hasTag checks if the tags slice contains the specified tag.
func hasTag(tags []string, tag string) bool {
	for _, t := range tags {
		if t == tag {
			return true
		}
	}
	return false
}

// collectTags gathers all unique tags from configured hosts.
func (s *Selector) collectTags() []string {
	tagSet := make(map[string]struct{})
	for name := range s.hosts {
		for _, tag := range s.hosts[name].Tags {
			tagSet[tag] = struct{}{}
		}
	}

	tags := make([]string, 0, len(tagSet))
	for tag := range tagSet {
		tags = append(tags, tag)
	}
	return tags
}

// formatTags returns a comma-separated list of tags.
func formatTags(tags []string) string {
	return util.JoinOrNone(tags)
}

// HostInfo returns information about all configured hosts.
// This is useful for interactive host selection UIs.
func (s *Selector) HostInfo() []HostInfoItem {
	s.mu.Lock()
	defer s.mu.Unlock()

	items := make([]HostInfoItem, 0, len(s.hosts))
	for name := range s.hosts {
		ssh := s.hosts[name].SSH
		if s.hosts[name].Local {
			ssh = []string{LocalAlias}
		}
		items = append(items, HostInfoItem{
			Name: name,
			SSH:  ssh,
			Dir:  config.ExpandRemote(s.hosts[name].Dir),
			Tags: s.hosts[name].Tags,
		})
	}

	// Sort by name for consistent ordering
	sort.Slice(items, func(i, j int) bool {
		return items[i].Name < items[j].Name
	})

	return items
}

// HostInfoItem contains information about a host for display purposes.
type HostInfoItem struct {
	Name string   // Host name from config
	SSH  []string // SSH aliases
	Dir  string   // Remote directory
	Tags []string // Tags for filtering
}

// HostCount returns the number of configured hosts.
func (s *Selector) HostCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.hosts)
}

// GetHostNames returns all configured host names.
// If hostOrder is set, returns hosts in that order (config priority).
// Otherwise returns hosts in alphabetical order for determinism.
func (s *Selector) GetHostNames() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.orderedHostNames()
}

// SelectHost connects to a specific host by name.
// Unlike Select, this does not use caching - each call creates a new connection.
// This is useful for load balancing where we need connections to multiple hosts.
//
// Returns the connection if successful, or an error if the host doesn't exist
// or all SSH aliases fail to connect.
func (s *Selector) SelectHost(hostName string) (*Connection, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	host, ok := s.hosts[hostName]
	if !ok {
		return nil, errors.New(errors.ErrHostNotFound,
			fmt.Sprintf("Host '%s' doesn't exist", hostName),
			fmt.Sprintf("Available hosts: %s", s.hostNames()))
	}

	if host.Local {
		conn := NewLocalHostConnection(hostName, host)
		s.emit(ConnectionEvent{Type: EventConnected, Alias: conn.Alias, Message: "running on this machine"})
		return conn, nil
	}

	if len(host.SSH) == 0 {
		return nil, errors.New(errors.ErrConfig,
			fmt.Sprintf("Host '%s' needs at least one SSH connection", hostName),
			"Add something like 'user@hostname' under the 'ssh:' section for this host.")
	}

	return s.trySSHAliases(hostName, host)
}

// SelectNextHost returns the next available host after skipping the specified hosts.
// Hosts are tried in alphabetical order for deterministic behavior.
// Returns an error if all hosts have been skipped.
func (s *Selector) SelectNextHost(skipHosts []string) (*Connection, error) {
	hostNames := s.GetHostNames()

	// Build skip set for O(1) lookup
	skipSet := make(map[string]bool, len(skipHosts))
	for _, name := range skipHosts {
		skipSet[name] = true
	}

	// Find the first host not in the skip list
	for _, hostName := range hostNames {
		if skipSet[hostName] {
			continue
		}

		conn, err := s.SelectHost(hostName)
		if errors.IsCode(err, errors.ErrInterrupted) {
			return nil, err
		}
		if err != nil {
			// Connection failed, this host should be skipped on retry
			continue
		}
		return conn, nil
	}

	// All hosts either skipped or failed to connect
	if len(skipHosts) >= len(hostNames) {
		return nil, errors.New(errors.ErrSSH,
			"All hosts have been tried",
			"No available hosts remaining. Check your host configuration and network connectivity.")
	}

	return nil, errors.New(errors.ErrSSH,
		"Couldn't connect to any remaining hosts",
		"All untried hosts failed to connect. Check your SSH configuration and network connectivity.")
}
