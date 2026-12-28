package host

import (
	"bytes"
	"net"
	"os"
	"testing"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	sshmock "github.com/rileyhilliard/rr/pkg/sshutil/testing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// skipIfNoSSH skips the test if SSH tests are disabled.
// Tests are skipped by default unless RR_TEST_SSH_HOST is explicitly set.
func skipIfNoSSH(t *testing.T) {
	t.Helper()
	if os.Getenv("RR_TEST_SKIP_SSH") == "1" {
		t.Skip("Skipping SSH test: RR_TEST_SKIP_SSH=1")
	}
	// Also skip if no explicit SSH host is configured (most CI environments)
	if os.Getenv("RR_TEST_SSH_HOST") == "" {
		t.Skip("Skipping SSH test: RR_TEST_SSH_HOST not set")
	}
}

// getTestSSHHost returns the SSH host for testing.
// closedLocalAddr returns a 127.0.0.1 address with nothing listening, so a
// dial to it is refused right away.
func closedLocalAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := l.Addr().String()
	require.NoError(t, l.Close())
	return addr
}

func getTestSSHHost() string {
	host := os.Getenv("RR_TEST_SSH_HOST")
	if host == "" {
		return "localhost"
	}
	return host
}

func TestProbeFailReason_String(t *testing.T) {
	tests := []struct {
		reason   ProbeFailReason
		expected string
	}{
		{ProbeFailTimeout, "connection timed out"},
		{ProbeFailRefused, "connection refused"},
		{ProbeFailUnreachable, "host unreachable"},
		{ProbeFailAuth, "authentication failed"},
		{ProbeFailHostKey, "host key verification failed"},
		{ProbeFailUnknown, "unknown error"},
	}

	for _, tt := range tests {
		result := tt.reason.String()
		if result != tt.expected {
			t.Errorf("ProbeFailReason(%d).String() = %q, want %q", tt.reason, result, tt.expected)
		}
	}
}

func TestProbeError_Error(t *testing.T) {
	err := &ProbeError{
		SSHAlias: "test-host",
		Reason:   ProbeFailTimeout,
		Cause:    nil,
	}

	errStr := err.Error()
	if errStr == "" {
		t.Error("ProbeError.Error() returned empty string")
	}

	if !containsString(errStr, "test-host") {
		t.Errorf("error string should contain host name: %q", errStr)
	}

	if !containsString(errStr, "timed out") {
		t.Errorf("error string should contain reason: %q", errStr)
	}
}

func TestProbe_Success(t *testing.T) {
	skipIfNoSSH(t)

	host := getTestSSHHost()
	latency, err := Probe(host, 10*time.Second)
	if err != nil {
		t.Fatalf("Probe(%q) failed: %v", host, err)
	}

	if latency <= 0 {
		t.Errorf("latency = %v, want > 0", latency)
	}

	t.Logf("Probe latency: %v", latency)
}

func TestProbe_InvalidHost(t *testing.T) {
	skipIfNoSSH(t)

	// Use a non-routable IP to ensure failure
	_, err := Probe("192.0.2.1", 1*time.Second)
	if err == nil {
		t.Fatal("Probe to invalid host should fail")
	}

	// Should be a ProbeError
	probeErr, ok := err.(*ProbeError)
	if !ok {
		t.Fatalf("error should be *ProbeError, got %T", err)
	}

	if probeErr.SSHAlias != "192.0.2.1" {
		t.Errorf("ProbeError.SSHAlias = %q, want '192.0.2.1'", probeErr.SSHAlias)
	}
}

func TestFirstReachable_Success(t *testing.T) {
	skipIfNoSSH(t)

	host := getTestSSHHost()
	// First alias is unreachable, second should work
	aliases := []string{"192.0.2.1", host}

	result, err := FirstReachable(aliases, 2*time.Second)
	if err != nil {
		t.Fatalf("FirstReachable failed: %v", err)
	}

	if result.SSHAlias != host {
		t.Errorf("result.SSHAlias = %q, want %q", result.SSHAlias, host)
	}

	if !result.Success {
		t.Error("result.Success should be true")
	}
}

func TestFirstReachable_AllFail(t *testing.T) {
	skipIfNoSSH(t)

	// All aliases are unreachable
	aliases := []string{"192.0.2.1", "192.0.2.2"}

	_, err := FirstReachable(aliases, 1*time.Second)
	if err == nil {
		t.Fatal("FirstReachable should fail when all aliases are unreachable")
	}
}

func TestFirstReachable_EmptyList(t *testing.T) {
	_, err := FirstReachable([]string{}, 1*time.Second)
	if err == nil {
		t.Fatal("FirstReachable should fail with empty list")
	}
}

func TestNewSelector(t *testing.T) {
	hosts := map[string]config.Host{
		"test": {SSH: []string{"localhost"}},
	}

	selector := NewSelector(hosts)
	if selector == nil {
		t.Fatal("NewSelector returned nil")
		return
	}

	if selector.timeout != DefaultProbeTimeout {
		t.Errorf("timeout = %v, want %v", selector.timeout, DefaultProbeTimeout)
	}
}

func TestSelector_SetTimeout(t *testing.T) {
	selector := NewSelector(nil)
	newTimeout := 30 * time.Second

	selector.SetTimeout(newTimeout)

	if selector.timeout != newTimeout {
		t.Errorf("timeout = %v, want %v", selector.timeout, newTimeout)
	}
}

func TestSelector_SetHostOrder(t *testing.T) {
	selector := NewSelector(nil)
	order := []string{"host-c", "host-a", "host-b"}

	selector.SetHostOrder(order)

	if len(selector.hostOrder) != 3 {
		t.Errorf("hostOrder length = %d, want 3", len(selector.hostOrder))
	}
	if selector.hostOrder[0] != "host-c" {
		t.Errorf("hostOrder[0] = %s, want host-c", selector.hostOrder[0])
	}
}

func TestSelector_ResolveHost_UsesHostOrder(t *testing.T) {
	// Create hosts with names that would sort differently alphabetically
	hosts := map[string]config.Host{
		"z-last":   {SSH: []string{"z-last.local"}},
		"a-first":  {SSH: []string{"a-first.local"}},
		"m-middle": {SSH: []string{"m-middle.local"}},
	}

	t.Run("without host order uses alphabetical", func(t *testing.T) {
		selector := NewSelector(hosts)
		// Without hostOrder, should pick "a-first" (first alphabetically)
		name, _, err := selector.resolveHost("")
		if err != nil {
			t.Fatalf("resolveHost failed: %v", err)
		}
		if name != "a-first" {
			t.Errorf("name = %s, want a-first (alphabetical)", name)
		}
	})

	t.Run("with host order uses priority", func(t *testing.T) {
		selector := NewSelector(hosts)
		// Set hostOrder with z-last first (non-alphabetical priority)
		selector.SetHostOrder([]string{"z-last", "m-middle", "a-first"})

		name, _, err := selector.resolveHost("")
		if err != nil {
			t.Fatalf("resolveHost failed: %v", err)
		}
		if name != "z-last" {
			t.Errorf("name = %s, want z-last (first in hostOrder)", name)
		}
	})

	t.Run("preferred host overrides host order", func(t *testing.T) {
		selector := NewSelector(hosts)
		selector.SetHostOrder([]string{"z-last", "m-middle", "a-first"})

		// Explicit preferred should override hostOrder
		name, _, err := selector.resolveHost("a-first")
		if err != nil {
			t.Fatalf("resolveHost failed: %v", err)
		}
		if name != "a-first" {
			t.Errorf("name = %s, want a-first (explicitly preferred)", name)
		}
	})

	t.Run("host order with missing hosts skips to next", func(t *testing.T) {
		selector := NewSelector(hosts)
		// Set hostOrder with a non-existent host first
		selector.SetHostOrder([]string{"nonexistent", "z-last", "m-middle"})

		name, _, err := selector.resolveHost("")
		if err != nil {
			t.Fatalf("resolveHost failed: %v", err)
		}
		// Should skip nonexistent and use z-last
		if name != "z-last" {
			t.Errorf("name = %s, want z-last (first valid in hostOrder)", name)
		}
	})
}

func TestSelector_Select_NoHosts(t *testing.T) {
	selector := NewSelector(map[string]config.Host{})

	_, err := selector.Select("")
	if err == nil {
		t.Fatal("Select should fail with no hosts configured")
	}
}

func TestSelector_Select_HostNotFound(t *testing.T) {
	hosts := map[string]config.Host{
		"existing": {SSH: []string{"localhost"}},
	}

	selector := NewSelector(hosts)

	_, err := selector.Select("nonexistent")
	if err == nil {
		t.Fatal("Select should fail when host not found")
	}
	if !errors.IsCode(err, errors.ErrHostNotFound) {
		t.Errorf("want ErrHostNotFound, got: %v", err)
	}
}

func TestSelector_Select_NoSSHAliases(t *testing.T) {
	hosts := map[string]config.Host{
		"empty": {SSH: []string{}},
	}

	selector := NewSelector(hosts)

	_, err := selector.Select("empty")
	if err == nil {
		t.Fatal("Select should fail when host has no SSH aliases")
	}
}

func TestSelector_Select_Success(t *testing.T) {
	skipIfNoSSH(t)

	host := getTestSSHHost()
	hosts := map[string]config.Host{
		"test": {
			SSH: []string{host},
			Dir: "/tmp/test",
		},
	}

	selector := NewSelector(hosts)
	selector.SetTimeout(10 * time.Second)
	defer selector.Close()

	conn, err := selector.Select("test")
	if err != nil {
		t.Fatalf("Select failed: %v", err)
	}

	if conn.Name != "test" {
		t.Errorf("conn.Name = %q, want 'test'", conn.Name)
	}

	if conn.Alias != host {
		t.Errorf("conn.Alias = %q, want %q", conn.Alias, host)
	}

	if conn.Client == nil {
		t.Error("conn.Client is nil")
	}

	if conn.Latency <= 0 {
		t.Errorf("conn.Latency = %v, want > 0", conn.Latency)
	}
}

func TestSelector_Select_CachesConnection(t *testing.T) {
	skipIfNoSSH(t)

	host := getTestSSHHost()
	hosts := map[string]config.Host{
		"test": {SSH: []string{host}},
	}

	selector := NewSelector(hosts)
	selector.SetTimeout(10 * time.Second)
	defer selector.Close()

	// First call
	conn1, err := selector.Select("test")
	if err != nil {
		t.Fatalf("First Select failed: %v", err)
	}

	// Second call should return cached connection
	conn2, err := selector.Select("test")
	if err != nil {
		t.Fatalf("Second Select failed: %v", err)
	}

	if conn1 != conn2 {
		t.Error("Second Select should return cached connection")
	}
}

func TestSelector_Select_DefaultHost(t *testing.T) {
	skipIfNoSSH(t)

	host := getTestSSHHost()
	hosts := map[string]config.Host{
		"default": {SSH: []string{host}},
	}

	selector := NewSelector(hosts)
	selector.SetTimeout(10 * time.Second)
	defer selector.Close()

	// Select without specifying a host should use first available
	conn, err := selector.Select("")
	if err != nil {
		t.Fatalf("Select failed: %v", err)
	}

	if conn.Name != "default" {
		t.Errorf("conn.Name = %q, want 'default'", conn.Name)
	}
}

func TestSelector_Close(t *testing.T) {
	skipIfNoSSH(t)

	host := getTestSSHHost()
	hosts := map[string]config.Host{
		"test": {SSH: []string{host}},
	}

	selector := NewSelector(hosts)
	selector.SetTimeout(10 * time.Second)

	// Create a connection
	_, err := selector.Select("test")
	if err != nil {
		t.Fatalf("Select failed: %v", err)
	}

	// Close should not return an error
	err = selector.Close()
	if err != nil {
		t.Errorf("Close failed: %v", err)
	}

	// Cache should be cleared
	if selector.GetCached() != nil {
		t.Error("cached connection should be nil after Close")
	}
}

func TestSelector_GetCached(t *testing.T) {
	hosts := map[string]config.Host{
		"test": {SSH: []string{"localhost"}},
	}

	selector := NewSelector(hosts)

	// Before any connection
	if selector.GetCached() != nil {
		t.Error("GetCached should return nil before any connection")
	}
}

func TestConnection_Close(t *testing.T) {
	// Test with nil client
	conn := &Connection{
		Name:   "test",
		Client: nil,
	}

	err := conn.Close()
	if err != nil {
		t.Errorf("Close with nil client should not return error: %v", err)
	}
}

func TestQuickSelect_Success(t *testing.T) {
	skipIfNoSSH(t)

	host := getTestSSHHost()
	hosts := map[string]config.Host{
		"test": {SSH: []string{host}},
	}

	conn, err := QuickSelect(hosts, "test")
	if err != nil {
		t.Fatalf("QuickSelect failed: %v", err)
	}
	defer conn.Close()

	if conn.Name != "test" {
		t.Errorf("conn.Name = %q, want 'test'", conn.Name)
	}
}

func TestSelector_Select_FallbackOnFirstAliasFail(t *testing.T) {
	skipIfNoSSH(t)

	host := getTestSSHHost()
	// The first alias refuses at once, so its failure is reported before the
	// second wins. A blackholed address (192.0.2.1) gets no EventFailed:
	// aliases dial in parallel and the race ends when the grace window does.
	refused := closedLocalAddr(t)
	hosts := map[string]config.Host{
		"test": {
			SSH: []string{refused, host},
			Dir: "/tmp/test",
		},
	}

	selector := NewSelector(hosts)
	selector.SetTimeout(2 * time.Second) // Short timeout for unreachable host
	defer selector.Close()

	// Track events
	var events []ConnectionEvent
	selector.SetEventHandler(func(event ConnectionEvent) {
		events = append(events, event)
	})

	conn, err := selector.Select("test")
	if err != nil {
		t.Fatalf("Select with fallback failed: %v", err)
	}

	// Should have connected via the second alias
	if conn.Alias != host {
		t.Errorf("conn.Alias = %q, want %q (fallback)", conn.Alias, host)
	}

	// Verify events were emitted
	if len(events) < 3 {
		t.Errorf("expected at least 3 events (try, fail, try, connect), got %d", len(events))
	}

	// First event should be trying the first alias
	if len(events) > 0 && events[0].Type != EventTrying {
		t.Errorf("first event type = %v, want EventTrying", events[0].Type)
	}

	// Should have a failure event for the unreachable host
	var sawFailure bool
	for _, e := range events {
		if e.Type == EventFailed && e.Alias == refused {
			sawFailure = true
			break
		}
	}
	if !sawFailure {
		t.Error("expected EventFailed for unreachable host")
	}

	// Should have a connected event for the working host
	var sawConnected bool
	for _, e := range events {
		if e.Type == EventConnected && e.Alias == host {
			sawConnected = true
			break
		}
	}
	if !sawConnected {
		t.Error("expected EventConnected for working host")
	}
}

func TestSelector_Select_AllAliasesFail(t *testing.T) {
	hosts := map[string]config.Host{
		"test": {
			// All aliases are unreachable
			SSH: []string{"192.0.2.1", "192.0.2.2"},
			Dir: "/tmp/test",
		},
	}

	selector := NewSelector(hosts)
	selector.SetTimeout(1 * time.Second) // Short timeout
	defer selector.Close()

	// Track events
	var failCount int
	selector.SetEventHandler(func(event ConnectionEvent) {
		if event.Type == EventFailed {
			failCount++
		}
	})

	_, err := selector.Select("test")
	if err == nil {
		t.Fatal("Select should fail when all aliases are unreachable")
	}

	// Should have tried both aliases
	if failCount != 2 {
		t.Errorf("expected 2 failure events, got %d", failCount)
	}
}

func TestSelector_EventHandler_CacheHit(t *testing.T) {
	skipIfNoSSH(t)

	host := getTestSSHHost()
	hosts := map[string]config.Host{
		"test": {SSH: []string{host}},
	}

	selector := NewSelector(hosts)
	selector.SetTimeout(10 * time.Second)
	defer selector.Close()

	// First call to establish connection
	_, err := selector.Select("test")
	if err != nil {
		t.Fatalf("First Select failed: %v", err)
	}

	// Track events for second call
	var events []ConnectionEvent
	selector.SetEventHandler(func(event ConnectionEvent) {
		events = append(events, event)
	})

	// Second call should hit cache
	_, err = selector.Select("test")
	if err != nil {
		t.Fatalf("Second Select failed: %v", err)
	}

	// Should have a cache hit event
	var sawCacheHit bool
	for _, e := range events {
		if e.Type == EventCacheHit {
			sawCacheHit = true
			break
		}
	}
	if !sawCacheHit {
		t.Error("expected EventCacheHit for cached connection")
	}
}

func TestConnectionEventType_String(t *testing.T) {
	tests := []struct {
		eventType ConnectionEventType
		expected  string
	}{
		{EventTrying, "trying"},
		{EventFailed, "failed"},
		{EventConnected, "connected"},
		{EventCacheHit, "cache_hit"},
		{ConnectionEventType(99), "unknown"},
	}

	for _, tt := range tests {
		result := tt.eventType.String()
		if result != tt.expected {
			t.Errorf("ConnectionEventType(%d).String() = %q, want %q", tt.eventType, result, tt.expected)
		}
	}
}

func TestSelector_SetEventHandler(t *testing.T) {
	selector := NewSelector(nil)

	var called bool
	selector.SetEventHandler(func(event ConnectionEvent) {
		called = true
	})

	// Emit an event manually to test the handler is set
	selector.emit(ConnectionEvent{Type: EventTrying, Alias: "test"})

	if !called {
		t.Error("event handler was not called")
	}
}

func TestSelector_emit_NoHandler(t *testing.T) {
	selector := NewSelector(nil)
	// Should not panic when no handler is set
	selector.emit(ConnectionEvent{Type: EventTrying, Alias: "test"})
}

// Helper function
func containsString(s, substr string) bool {
	return len(s) >= len(substr) && (s == substr || len(s) > 0 && containsBytes([]byte(s), []byte(substr)))
}

func containsBytes(s, substr []byte) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if bytes.Equal(s[i:i+len(substr)], substr) {
			return true
		}
	}
	return false
}

func TestSelector_LocalFallback_Enabled(t *testing.T) {
	hosts := map[string]config.Host{
		"test": {
			// All aliases are unreachable
			SSH: []string{"192.0.2.1", "192.0.2.2"},
			Dir: "/tmp/test",
		},
	}

	selector := NewSelector(hosts)
	selector.SetTimeout(1 * time.Second) // Short timeout
	selector.SetLocalFallback(true)      // Enable local fallback
	defer selector.Close()

	// Track events
	var sawLocalFallback bool
	var fallbackReason string
	selector.SetEventHandler(func(event ConnectionEvent) {
		if event.Type == EventLocalFallback {
			sawLocalFallback = true
			fallbackReason = event.Reason
		}
	})

	conn, err := selector.Select("test")

	// Should succeed with local fallback
	if err != nil {
		t.Fatalf("Select with local fallback should succeed: %v", err)
	}

	// Connection should be local
	if !conn.IsLocal {
		t.Error("expected conn.IsLocal to be true")
	}

	if conn.Name != "local" {
		t.Errorf("conn.Name = %q, want 'local'", conn.Name)
	}

	if conn.Alias != "local" {
		t.Errorf("conn.Alias = %q, want 'local'", conn.Alias)
	}

	if conn.Client != nil {
		t.Error("expected conn.Client to be nil for local connection")
	}

	if !sawLocalFallback {
		t.Error("expected EventLocalFallback event")
	}
	if fallbackReason != LocalReasonHostsUnreachable {
		t.Errorf("fallback reason = %q, want %q", fallbackReason, LocalReasonHostsUnreachable)
	}
}

func TestSelector_LocalFallback_NoHostsReason(t *testing.T) {
	selector := NewSelector(map[string]config.Host{})
	selector.SetLocalFallback(true)
	defer selector.Close()

	var reason string
	selector.SetEventHandler(func(event ConnectionEvent) {
		if event.Type == EventLocalFallback {
			reason = event.Reason
		}
	})

	conn, err := selector.Select("")
	if err != nil {
		t.Fatalf("Select: %v", err)
	}
	if !conn.IsLocal {
		t.Error("expected a local connection")
	}
	if reason != LocalReasonMode {
		t.Errorf("fallback reason = %q, want %q", reason, LocalReasonMode)
	}
}

func TestDescribeLocalReason(t *testing.T) {
	tests := map[string]string{
		LocalReasonFlag:             "--local",
		LocalReasonMode:             "local mode, no remote hosts configured",
		LocalReasonHostsUnreachable: "all remote hosts unreachable",
		LocalReasonAllHostsLocked:   "all remote hosts locked",
	}
	for reason, want := range tests {
		if got := DescribeLocalReason(reason); got != want {
			t.Errorf("DescribeLocalReason(%q) = %q, want %q", reason, got, want)
		}
	}
}

func TestSelector_LocalFallback_Disabled(t *testing.T) {
	hosts := map[string]config.Host{
		"test": {
			// All aliases are unreachable
			SSH: []string{"192.0.2.1"},
			Dir: "/tmp/test",
		},
	}

	selector := NewSelector(hosts)
	selector.SetTimeout(1 * time.Second) // Short timeout
	selector.SetLocalFallback(false)     // Disabled (default)
	defer selector.Close()

	_, err := selector.Select("test")

	// Should fail since local fallback is disabled
	if err == nil {
		t.Fatal("Select without local fallback should fail when all hosts unreachable")
	}

	// Error message should suggest enabling local_fallback
	if !containsString(err.Error(), "local_fallback") {
		t.Errorf("error should mention local_fallback: %v", err)
	}
}

// The local_fallback advice is on its own line, because the advice for the
// failure can end in a command to copy.
func TestSelector_LocalFallback_AdviceIsOnItsOwnLine(t *testing.T) {
	selector := NewSelector(map[string]config.Host{"test": {SSH: []string{closedLocalAddr(t)}, Dir: "/tmp/test"}})
	defer selector.Close()

	_, err := selector.Select("test")

	var structured *errors.Error
	require.ErrorAs(t, err, &structured)
	assert.Regexp(t, `\S\nYou can also set 'local_fallback: true' in \.rr\.yaml`, structured.Suggestion)
}

func TestSelector_LocalFallback_CachesConnection(t *testing.T) {
	hosts := map[string]config.Host{
		"test": {
			SSH: []string{"192.0.2.1"},
			Dir: "/tmp/test",
		},
	}

	selector := NewSelector(hosts)
	selector.SetTimeout(1 * time.Second)
	selector.SetLocalFallback(true)
	defer selector.Close()

	// First call
	conn1, err := selector.Select("test")
	if err != nil {
		t.Fatalf("First Select failed: %v", err)
	}

	// Set up event handler for second call
	var sawCacheHit bool
	selector.SetEventHandler(func(event ConnectionEvent) {
		if event.Type == EventCacheHit {
			sawCacheHit = true
		}
	})

	// Second call should return cached local connection
	conn2, err := selector.Select("test")
	if err != nil {
		t.Fatalf("Second Select failed: %v", err)
	}

	if conn1 != conn2 {
		t.Error("Second Select should return cached connection")
	}

	if !sawCacheHit {
		t.Error("expected EventCacheHit for cached local connection")
	}
}

func TestSelector_SetLocalFallback(t *testing.T) {
	selector := NewSelector(nil)

	// Default should be false
	if selector.localFallback {
		t.Error("localFallback should be false by default")
	}

	selector.SetLocalFallback(true)
	if !selector.localFallback {
		t.Error("SetLocalFallback(true) should enable local fallback")
	}

	selector.SetLocalFallback(false)
	if selector.localFallback {
		t.Error("SetLocalFallback(false) should disable local fallback")
	}
}

func TestConnectionEventType_LocalFallback_String(t *testing.T) {
	result := EventLocalFallback.String()
	if result != "local_fallback" {
		t.Errorf("EventLocalFallback.String() = %q, want 'local_fallback'", result)
	}
}

func TestConnection_IsLocal_Field(t *testing.T) {
	// Remote connection
	remoteConn := &Connection{
		Name:    "test",
		Alias:   "test-alias",
		IsLocal: false,
	}
	if remoteConn.IsLocal {
		t.Error("remote connection should have IsLocal = false")
	}

	// Local connection
	localConn := &Connection{
		Name:    "local",
		Alias:   "local",
		IsLocal: true,
	}
	if !localConn.IsLocal {
		t.Error("local connection should have IsLocal = true")
	}
}

func TestConnection_Alive_LocalConnection(t *testing.T) {
	// Local connection should always be considered alive
	localConn := &Connection{
		Name:    "local",
		Alias:   "local",
		IsLocal: true,
		Client:  nil, // No client for local
	}

	if !localConn.Alive() {
		t.Error("local connection should be considered alive")
	}
}

func TestFormatFailedAliases(t *testing.T) {
	tests := []struct {
		aliases  []string
		expected string
	}{
		{[]string{}, "(none)"},
		{[]string{"host1"}, "host1"},
		{[]string{"host1", "host2"}, "host1, host2"},
		{[]string{"a", "b", "c"}, "a, b, c"},
	}

	for _, tt := range tests {
		result := formatFailedAliases(tt.aliases)
		if result != tt.expected {
			t.Errorf("formatFailedAliases(%v) = %q, want %q", tt.aliases, result, tt.expected)
		}
	}
}

func TestHasTag(t *testing.T) {
	tests := []struct {
		tags     []string
		tag      string
		expected bool
	}{
		{[]string{"gpu", "fast", "dev"}, "gpu", true},
		{[]string{"gpu", "fast", "dev"}, "fast", true},
		{[]string{"gpu", "fast", "dev"}, "slow", false},
		{[]string{}, "anything", false},
		{[]string{"production"}, "production", true},
		{[]string{"prod"}, "production", false}, // Exact match required
	}

	for _, tt := range tests {
		result := hasTag(tt.tags, tt.tag)
		if result != tt.expected {
			t.Errorf("hasTag(%v, %q) = %v, want %v", tt.tags, tt.tag, result, tt.expected)
		}
	}
}

func TestFormatTags(t *testing.T) {
	tests := []struct {
		tags     []string
		expected string
	}{
		{[]string{}, "(none)"},
		{[]string{"gpu"}, "gpu"},
		{[]string{"gpu", "fast"}, "gpu, fast"},
		{[]string{"a", "b", "c"}, "a, b, c"},
	}

	for _, tt := range tests {
		result := formatTags(tt.tags)
		if result != tt.expected {
			t.Errorf("formatTags(%v) = %q, want %q", tt.tags, result, tt.expected)
		}
	}
}

func TestSelector_collectTags(t *testing.T) {
	hosts := map[string]config.Host{
		"host1": {SSH: []string{"localhost"}, Tags: []string{"gpu", "fast"}},
		"host2": {SSH: []string{"localhost"}, Tags: []string{"cpu", "fast"}},
		"host3": {SSH: []string{"localhost"}, Tags: []string{}},
	}

	selector := NewSelector(hosts)
	tags := selector.collectTags()

	// Should have all unique tags
	tagMap := make(map[string]bool)
	for _, tag := range tags {
		tagMap[tag] = true
	}

	expectedTags := []string{"gpu", "fast", "cpu"}
	for _, expected := range expectedTags {
		if !tagMap[expected] {
			t.Errorf("collectTags() missing expected tag %q, got %v", expected, tags)
		}
	}

	if len(tags) != 3 {
		t.Errorf("collectTags() returned %d tags, want 3 unique tags", len(tags))
	}
}

func TestSelector_SelectByTag_NoMatchingHosts(t *testing.T) {
	hosts := map[string]config.Host{
		"host1": {SSH: []string{"localhost"}, Tags: []string{"gpu", "fast"}},
		"host2": {SSH: []string{"localhost"}, Tags: []string{"cpu", "slow"}},
	}

	selector := NewSelector(hosts)

	_, err := selector.SelectByTag("nonexistent")
	if err == nil {
		t.Fatal("SelectByTag should fail when no hosts have the requested tag")
	}

	// Error message should mention the tag
	if !containsString(err.Error(), "nonexistent") {
		t.Errorf("error should mention the missing tag: %v", err)
	}
}

func TestSelector_SelectByTag_NoTagsConfigured(t *testing.T) {
	hosts := map[string]config.Host{
		"host1": {SSH: []string{"localhost"}, Tags: []string{}},
		"host2": {SSH: []string{"localhost"}}, // Tags is nil
	}

	selector := NewSelector(hosts)

	_, err := selector.SelectByTag("any")
	if err == nil {
		t.Fatal("SelectByTag should fail when no hosts have tags configured")
	}
	if !containsString(err.Error(), "Add tags to your hosts in ~/.rr/config.yaml.") {
		t.Errorf("error should name the file that has the hosts: %v", err)
	}
}

func TestSelector_SelectByTag_Success(t *testing.T) {
	skipIfNoSSH(t)

	host := getTestSSHHost()
	hosts := map[string]config.Host{
		"gpu-host": {
			SSH:  []string{host},
			Tags: []string{"gpu", "fast"},
			Dir:  "/tmp/test",
		},
		"cpu-host": {
			SSH:  []string{"192.0.2.1"}, // Unreachable
			Tags: []string{"cpu", "slow"},
			Dir:  "/tmp/test",
		},
	}

	selector := NewSelector(hosts)
	selector.SetTimeout(10 * time.Second)
	defer selector.Close()

	conn, err := selector.SelectByTag("gpu")
	if err != nil {
		t.Fatalf("SelectByTag(\"gpu\") failed: %v", err)
	}

	if conn.Name != "gpu-host" {
		t.Errorf("conn.Name = %q, want 'gpu-host'", conn.Name)
	}

	// Verify the connection works
	if conn.Client == nil {
		t.Error("conn.Client should not be nil")
	}
}

// --tag picks the first tagged host in priority order: the project's hosts:
// order when set, alphabetical otherwise. It doesn't fall over to the next
// tagged host; only a run without --host or --tag load-balances. Local hosts
// skip the dial, so this needs no SSH server.
func TestSelector_SelectByTag_FollowsHostOrder(t *testing.T) {
	hosts := map[string]config.Host{
		"alpha":    {Local: true, Tags: []string{"fast"}},
		"zeta":     {Local: true, Tags: []string{"fast"}},
		"untagged": {Local: true},
	}
	tests := []struct {
		name  string
		order []string
		want  string
	}{
		{"project order", []string{"untagged", "zeta", "alpha"}, "zeta"},
		{"alphabetical without an order", nil, "alpha"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			selector := NewSelector(hosts)
			selector.SetHostOrder(tt.order)
			defer selector.Close()

			conn, err := selector.SelectByTag("fast")

			require.NoError(t, err)
			assert.Equal(t, tt.want, conn.Name)
		})
	}
}

func TestSelector_SelectByTag_CachesConnection(t *testing.T) {
	skipIfNoSSH(t)

	host := getTestSSHHost()
	hosts := map[string]config.Host{
		"tagged": {
			SSH:  []string{host},
			Tags: []string{"gpu"},
			Dir:  "/tmp/test",
		},
	}

	selector := NewSelector(hosts)
	selector.SetTimeout(10 * time.Second)
	defer selector.Close()

	// First call
	conn1, err := selector.SelectByTag("gpu")
	if err != nil {
		t.Fatalf("First SelectByTag failed: %v", err)
	}

	// Second call should return cached connection
	var sawCacheHit bool
	selector.SetEventHandler(func(event ConnectionEvent) {
		if event.Type == EventCacheHit {
			sawCacheHit = true
		}
	})

	conn2, err := selector.Select("") // Use regular Select to check cache
	if err != nil {
		t.Fatalf("Second Select failed: %v", err)
	}

	if conn1 != conn2 {
		t.Error("Second call should return cached connection")
	}

	if !sawCacheHit {
		t.Error("expected EventCacheHit for cached connection")
	}
}

func TestSelector_SelectByTag_LocalFallback(t *testing.T) {
	hosts := map[string]config.Host{
		"unreachable": {
			SSH:  []string{"192.0.2.1"}, // Unreachable
			Tags: []string{"test"},
			Dir:  "/tmp/test",
		},
	}

	selector := NewSelector(hosts)
	selector.SetTimeout(1 * time.Second)
	selector.SetLocalFallback(true) // Enable local fallback
	defer selector.Close()

	conn, err := selector.SelectByTag("test")
	if err != nil {
		t.Fatalf("SelectByTag with local fallback should succeed: %v", err)
	}

	if !conn.IsLocal {
		t.Error("expected conn.IsLocal to be true")
	}

	if conn.Name != "local" {
		t.Errorf("conn.Name = %q, want 'local'", conn.Name)
	}
}

func TestConnection_Alive_NilConnection(t *testing.T) {
	var conn *Connection
	if conn.Alive() {
		t.Error("Alive() on a nil connection should return false")
	}
}

func TestConnection_Alive_NilClient(t *testing.T) {
	conn := &Connection{
		Name:    "test",
		IsLocal: false,
		Client:  nil,
	}

	if conn.Alive() {
		t.Error("Alive should return false when Client is nil")
	}
}

func TestConnection_Alive_WithMockClient(t *testing.T) {
	mockClient := sshmock.NewMockClient("testhost")

	conn := &Connection{
		Name:    "test",
		IsLocal: false,
		Client:  mockClient,
	}

	// Mock client should return true when connection is open
	if !conn.Alive() {
		t.Error("Alive should return true for open mock connection")
	}

	// After closing, should return false
	mockClient.Close()

	if conn.Alive() {
		t.Error("Alive should return false after connection is closed")
	}
}

// A peer that stops answering without closing the TCP connection (a sleep or
// silent network drop) must not hang the check until the OS gives up on TCP.
func TestConnection_Alive_UnansweredKeepaliveTimesOut(t *testing.T) {
	prev := aliveTimeout
	aliveTimeout = 50 * time.Millisecond
	t.Cleanup(func() { aliveTimeout = prev })

	client := &unansweredClient{MockClient: sshmock.NewMockClient("testhost"), closed: make(chan struct{})}
	conn := &Connection{Name: "test", Client: client}

	start := time.Now()
	alive := conn.Alive()

	if alive {
		t.Error("Alive should return false when the keepalive gets no reply")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("Alive took %v, want it bounded by aliveTimeout", elapsed)
	}
	select {
	case <-client.closed:
	default:
		t.Error("Alive should close the client so the blocked request is released")
	}
}

// unansweredClient's keepalive blocks until the client is closed, like a
// request to a peer that has silently gone away.
type unansweredClient struct {
	*sshmock.MockClient
	closed chan struct{}
}

func (c *unansweredClient) SendRequest(string, bool, []byte) (bool, []byte, error) {
	<-c.closed
	return false, nil, errors.New(errors.ErrSSH, "connection closed", "")
}

func (c *unansweredClient) Close() error {
	close(c.closed)
	return nil
}

// ============================================================================
// GetHostNames tests
// ============================================================================

func TestSelector_GetHostNames_Empty(t *testing.T) {
	selector := NewSelector(nil)
	names := selector.GetHostNames()
	if len(names) != 0 {
		t.Errorf("GetHostNames() returned %d names, want 0", len(names))
	}
}

func TestSelector_GetHostNames_Sorted(t *testing.T) {
	hosts := map[string]config.Host{
		"zebra": {SSH: []string{"localhost"}},
		"apple": {SSH: []string{"localhost"}},
		"mango": {SSH: []string{"localhost"}},
	}

	selector := NewSelector(hosts)
	names := selector.GetHostNames()

	expected := []string{"apple", "mango", "zebra"}
	if len(names) != len(expected) {
		t.Fatalf("GetHostNames() returned %d names, want %d", len(names), len(expected))
	}

	for i, name := range names {
		if name != expected[i] {
			t.Errorf("GetHostNames()[%d] = %q, want %q", i, name, expected[i])
		}
	}
}

func TestSelector_GetHostNames_UsesHostOrder(t *testing.T) {
	hosts := map[string]config.Host{
		"zebra": {SSH: []string{"localhost"}},
		"apple": {SSH: []string{"localhost"}},
		"mango": {SSH: []string{"localhost"}},
	}

	selector := NewSelector(hosts)
	// Set custom order (non-alphabetical)
	selector.SetHostOrder([]string{"mango", "zebra", "apple"})
	names := selector.GetHostNames()

	expected := []string{"mango", "zebra", "apple"}
	if len(names) != len(expected) {
		t.Fatalf("GetHostNames() returned %d names, want %d", len(names), len(expected))
	}

	for i, name := range names {
		if name != expected[i] {
			t.Errorf("GetHostNames()[%d] = %q, want %q", i, name, expected[i])
		}
	}
}

func TestSelector_GetHostNames_HostOrderFiltersNonExistent(t *testing.T) {
	hosts := map[string]config.Host{
		"zebra": {SSH: []string{"localhost"}},
		"apple": {SSH: []string{"localhost"}},
	}

	selector := NewSelector(hosts)
	// Set order with a non-existent host
	selector.SetHostOrder([]string{"mango", "zebra", "nonexistent", "apple"})
	names := selector.GetHostNames()

	// Should only return hosts that exist
	expected := []string{"zebra", "apple"}
	if len(names) != len(expected) {
		t.Fatalf("GetHostNames() returned %d names, want %d", len(names), len(expected))
	}

	for i, name := range names {
		if name != expected[i] {
			t.Errorf("GetHostNames()[%d] = %q, want %q", i, name, expected[i])
		}
	}
}

// ============================================================================
// SelectHost tests
// ============================================================================

func TestSelector_SelectHost_NotFound(t *testing.T) {
	hosts := map[string]config.Host{
		"host1": {SSH: []string{"localhost"}},
	}

	selector := NewSelector(hosts)

	_, err := selector.SelectHost("nonexistent")
	if err == nil {
		t.Fatal("SelectHost should fail for non-existent host")
	}

	if !containsString(err.Error(), "nonexistent") {
		t.Errorf("error should mention the missing host: %v", err)
	}
	if !errors.IsCode(err, errors.ErrHostNotFound) {
		t.Errorf("want ErrHostNotFound, got: %v", err)
	}
}

func TestSelector_SelectHost_NoSSH(t *testing.T) {
	hosts := map[string]config.Host{
		"host1": {SSH: []string{}, Dir: "/tmp"},
	}

	selector := NewSelector(hosts)

	_, err := selector.SelectHost("host1")
	if err == nil {
		t.Fatal("SelectHost should fail when host has no SSH aliases")
	}
}

func TestSelector_SelectHost_Success(t *testing.T) {
	skipIfNoSSH(t)

	host := getTestSSHHost()
	hosts := map[string]config.Host{
		"myhost": {
			SSH: []string{host},
			Dir: "/tmp/test",
		},
	}

	selector := NewSelector(hosts)
	selector.SetTimeout(10 * time.Second)

	conn, err := selector.SelectHost("myhost")
	if err != nil {
		t.Fatalf("SelectHost failed: %v", err)
	}

	if conn.Name != "myhost" {
		t.Errorf("conn.Name = %q, want 'myhost'", conn.Name)
	}

	if conn.Client == nil {
		t.Error("conn.Client should not be nil")
	}

	conn.Close()
}

func TestSelector_SelectHost_DoesNotCache(t *testing.T) {
	skipIfNoSSH(t)

	host := getTestSSHHost()
	hosts := map[string]config.Host{
		"myhost": {
			SSH: []string{host},
			Dir: "/tmp/test",
		},
	}

	selector := NewSelector(hosts)
	selector.SetTimeout(10 * time.Second)
	defer selector.Close()

	// First call
	conn1, err := selector.SelectHost("myhost")
	if err != nil {
		t.Fatalf("First SelectHost failed: %v", err)
	}

	// Second call should create a new connection (not use cache)
	conn2, err := selector.SelectHost("myhost")
	if err != nil {
		t.Fatalf("Second SelectHost failed: %v", err)
	}

	// The connections should be different objects (not cached)
	if conn1 == conn2 {
		t.Error("SelectHost should not cache connections")
	}

	conn1.Close()
	conn2.Close()
}

// ============================================================================
// SelectNextHost tests
// ============================================================================

func TestSelector_SelectNextHost_NoHosts(t *testing.T) {
	selector := NewSelector(nil)

	_, err := selector.SelectNextHost(nil)
	if err == nil {
		t.Fatal("SelectNextHost should fail when no hosts configured")
	}
}

func TestSelector_SelectNextHost_AllSkipped(t *testing.T) {
	hosts := map[string]config.Host{
		"host1": {SSH: []string{"localhost"}},
		"host2": {SSH: []string{"localhost"}},
	}

	selector := NewSelector(hosts)

	_, err := selector.SelectNextHost([]string{"host1", "host2"})
	if err == nil {
		t.Fatal("SelectNextHost should fail when all hosts are skipped")
	}

	if !containsString(err.Error(), "All hosts have been tried") {
		t.Errorf("error message should indicate all hosts tried: %v", err)
	}
}

func TestSelector_SelectNextHost_SkipsHosts(t *testing.T) {
	skipIfNoSSH(t)

	host := getTestSSHHost()
	hosts := map[string]config.Host{
		"alpha": {SSH: []string{host}, Dir: "/tmp"}, // Reachable
		"beta":  {SSH: []string{host}, Dir: "/tmp"}, // Reachable
		"gamma": {SSH: []string{host}, Dir: "/tmp"}, // Reachable
	}

	selector := NewSelector(hosts)
	selector.SetTimeout(10 * time.Second)

	// Skip "alpha", should get "beta" (next in alphabetical order)
	conn, err := selector.SelectNextHost([]string{"alpha"})
	if err != nil {
		t.Fatalf("SelectNextHost failed: %v", err)
	}

	if conn.Name != "beta" {
		t.Errorf("conn.Name = %q, want 'beta' (next after skipping alpha)", conn.Name)
	}

	conn.Close()
}

func TestSelector_SelectNextHost_SkipsUnreachable(t *testing.T) {
	skipIfNoSSH(t)

	host := getTestSSHHost()
	hosts := map[string]config.Host{
		"alpha": {SSH: []string{"192.0.2.1"}, Dir: "/tmp"}, // Unreachable
		"beta":  {SSH: []string{host}, Dir: "/tmp"},        // Reachable
	}

	selector := NewSelector(hosts)
	selector.SetTimeout(2 * time.Second)

	// Don't skip any, but alpha is unreachable, so should get beta
	conn, err := selector.SelectNextHost(nil)
	if err != nil {
		t.Fatalf("SelectNextHost failed: %v", err)
	}

	if conn.Name != "beta" {
		t.Errorf("conn.Name = %q, want 'beta' (alpha was unreachable)", conn.Name)
	}

	conn.Close()
}

// ============================================================================
// Regression test: resolveHost and GetHostNames must use same ordering
// ============================================================================

// TestSelector_ResolveHostAndGetHostNames_SameOrdering ensures that resolveHost()
// and GetHostNames() use the same host ordering logic. This is a regression test
// for a bug where these two methods had duplicate ordering code that drifted out
// of sync - GetHostNames was sorting alphabetically while resolveHost respected
// hostOrder, causing load-balanced workflows to select the wrong host.
func TestSelector_ResolveHostAndGetHostNames_SameOrdering(t *testing.T) {
	// Create hosts with names that would sort differently alphabetically
	hosts := map[string]config.Host{
		"z-last":   {SSH: []string{"z-last.local"}},
		"a-first":  {SSH: []string{"a-first.local"}},
		"m-middle": {SSH: []string{"m-middle.local"}},
	}

	t.Run("without host order both use alphabetical", func(t *testing.T) {
		selector := NewSelector(hosts)

		// Get the host that resolveHost would pick
		resolvedName, _, err := selector.resolveHost("")
		if err != nil {
			t.Fatalf("resolveHost failed: %v", err)
		}

		// Get the first host from GetHostNames
		hostNames := selector.GetHostNames()
		if len(hostNames) == 0 {
			t.Fatal("GetHostNames returned empty list")
		}

		// Both should return the same first host (alphabetically: "a-first")
		if resolvedName != hostNames[0] {
			t.Errorf("resolveHost returned %q but GetHostNames[0] is %q - these must be consistent",
				resolvedName, hostNames[0])
		}
		if resolvedName != "a-first" {
			t.Errorf("expected alphabetically first host 'a-first', got %q", resolvedName)
		}
	})

	t.Run("with host order both use priority order", func(t *testing.T) {
		selector := NewSelector(hosts)
		// Set a non-alphabetical priority order
		selector.SetHostOrder([]string{"z-last", "m-middle", "a-first"})

		// Get the host that resolveHost would pick
		resolvedName, _, err := selector.resolveHost("")
		if err != nil {
			t.Fatalf("resolveHost failed: %v", err)
		}

		// Get the first host from GetHostNames
		hostNames := selector.GetHostNames()
		if len(hostNames) == 0 {
			t.Fatal("GetHostNames returned empty list")
		}

		// Both should return the same first host (priority order: "z-last")
		if resolvedName != hostNames[0] {
			t.Errorf("REGRESSION: resolveHost returned %q but GetHostNames[0] is %q - these must be consistent",
				resolvedName, hostNames[0])
		}
		if resolvedName != "z-last" {
			t.Errorf("expected priority-first host 'z-last', got %q", resolvedName)
		}

		// Verify full list order matches expected priority order
		expected := []string{"z-last", "m-middle", "a-first"}
		for i, name := range hostNames {
			if name != expected[i] {
				t.Errorf("GetHostNames()[%d] = %q, want %q", i, name, expected[i])
			}
		}
	})

	t.Run("with partial host order both skip missing hosts", func(t *testing.T) {
		selector := NewSelector(hosts)
		// Set order with a non-existent host first
		selector.SetHostOrder([]string{"nonexistent", "m-middle", "z-last"})

		// Get the host that resolveHost would pick (should skip nonexistent)
		resolvedName, _, err := selector.resolveHost("")
		if err != nil {
			t.Fatalf("resolveHost failed: %v", err)
		}

		// Get the first host from GetHostNames (should also skip nonexistent)
		hostNames := selector.GetHostNames()
		if len(hostNames) == 0 {
			t.Fatal("GetHostNames returned empty list")
		}

		// Both should skip the nonexistent host and return m-middle
		if resolvedName != hostNames[0] {
			t.Errorf("REGRESSION: resolveHost returned %q but GetHostNames[0] is %q - these must be consistent",
				resolvedName, hostNames[0])
		}
		if resolvedName != "m-middle" {
			t.Errorf("expected 'm-middle' (first valid in order), got %q", resolvedName)
		}
	})
}
