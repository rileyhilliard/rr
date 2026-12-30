package sshutil

import (
	"bytes"
	"context"
	"crypto/ed25519"
	stderrors "errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/kevinburke/ssh_config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/util"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"golang.org/x/crypto/ssh/knownhosts"
)

// Client wraps an SSH connection with additional metadata.
type Client struct {
	*ssh.Client
	Host    string // The original host/alias used to connect
	Address string // The resolved address (host:port)
	jobs    jobRecord

	firstAnswer      sync.Once
	answered, closed func()
}

// matchWarningOnce ensures the SSH config Match directive warning is only shown once per process.
var matchWarningOnce sync.Once

// WarningHandler is a function that handles warning messages.
// If nil, warnings are printed to stderr via log.Printf.
var WarningHandler func(message string)

// emitWarning sends a warning through the configured handler or falls back to log.Printf.
func emitWarning(message string) {
	if WarningHandler != nil {
		WarningHandler(message)
	} else {
		log.Printf("Warning: %s", message)
	}
}

// Dial establishes an SSH connection to the specified host.
// The host can be:
//   - An SSH config alias (e.g., "myserver")
//   - A hostname (e.g., "192.168.1.100")
//   - A user@hostname (e.g., "user@192.168.1.100")
//   - A hostname:port (e.g., "192.168.1.100:2222")
//
// Connection settings are resolved from ~/.ssh/config when available. A user
// or port in host wins over the config's.
//
// timeout covers everything up to the server's host key: connecting, any
// proxy, and the server answering. Zero means no limit. Authentication has its
// own limit, authTimeout.
func Dial(host string, timeout time.Duration) (*Client, error) {
	return DialWhen(host, timeout, nil)
}

// DialWhen calls mayLogIn once after accepting the server's host key and
// before authenticating. An error stops the dial without a login. A nil
// callback lets authentication proceed immediately.
func DialWhen(host string, timeout time.Duration, mayLogIn func() error) (*Client, error) {
	return DialWhenContext(context.Background(), host, timeout, mayLogIn)
}

// DialWhenContext lets an alias that connected cancel the other dials.
// Cancellation stops the dial, including a pending agent signature, but
// leaves a returned client open. A blocking mayLogIn must also observe ctx.
func DialWhenContext(ctx context.Context, host string, timeout time.Duration, mayLogIn func() error) (*Client, error) {
	// Resolve connection settings from SSH config
	settings := resolveSSHSettings(host)

	// Build SSH client config
	config, err := buildSSHConfigContext(ctx, settings)
	if settings.agent != nil {
		// Only the handshake uses the agent. After an authentication timeout
		// this also ends the signature it may still be waiting for.
		defer settings.agent.close()
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		// If buildSSHConfig already returned a structured error, pass it through
		var rrErr *errors.Error
		if stderrors.As(err, &rrErr) {
			return nil, err
		}
		return nil, errors.WrapWithCode(err, errors.ErrSSH,
			fmt.Sprintf("Couldn't set up SSH for '%s'", host),
			"Check your keys are loaded: ssh-add -l")
	}

	var hostKeyLimit <-chan time.Time
	if timeout != 0 {
		hostKeyLimit = time.After(timeout)
	}
	conn, err := dialTransport(ctx, host, settings, timeout)
	if err != nil {
		return nil, err
	}

	stop := context.AfterFunc(ctx, func() { conn.Close() })
	client, err := handshake(conn, settings.address(), config, hostKeyLimit, mayLogIn)
	// Cancellation can close the agent before it reaches the transport.
	// If we stopped the transport callback, we still owe the close.
	if stopped := stop(); ctx.Err() != nil {
		if stopped {
			conn.Close()
		}
		return nil, ctx.Err()
	}
	if err != nil {
		conn.Close()
		return nil, handshakeFailure(host, settings, timeout, conn, err)
	}
	return &Client{Client: client, Host: host, Address: settings.address()}, nil
}

func dialTransport(ctx context.Context, host string, settings *sshSettings, timeout time.Duration) (net.Conn, error) {
	if !settings.hasProxy() {
		dialer := net.Dialer{Timeout: timeout}
		conn, err := dialer.DialContext(ctx, "tcp", settings.address())
		if err != nil {
			return nil, errors.WrapWithCode(err, errors.ErrSSH,
				fmt.Sprintf("Can't reach '%s' at %s", host, settings.address()),
				suggestionForDialError(err))
		}
		return conn, nil
	}

	conn, err := startProxy(proxyCmd(ParseTarget(host).Host, settings), settings)
	if err == nil {
		return conn, nil
	}
	var startErr *proxyStartError
	if stderrors.As(err, &startErr) {
		return nil, proxyStartFailure(host, settings, startErr)
	}
	var stderr string
	var exitErr *proxyExitError
	if stderrors.As(err, &exitErr) {
		stderr = exitErr.stderr
		// A proxy that exits cleanly without a word has relayed a
		// connection the target closed.
		if stderr == "" && exitErr.err == nil {
			return nil, targetClosed(host, settings, err)
		}
	}
	return nil, proxyFailure(host, settings, timeout, &ProxyError{Stderr: stderr, Err: err})
}

func handshakeFailure(host string, settings *sshSettings, timeout time.Duration, conn net.Conn, err error) error {
	if denied, ok := err.(*loginDenied); ok {
		return denied.error
	}

	if stderrors.Is(err, ErrAuthUnfinished) {
		return authUnfinished(host, settings.address())
	}
	hostKeyTimedOut := stderrors.Is(err, errHostKeyTimeout)

	// Through a proxy, a timeout, or a dropped connection the proxy
	// explained, is the proxy failing to reach the target. Close has
	// waited for it to exit, so what it printed is complete. A connection
	// dropped without a word from the proxy is the target closing it (ssh
	// always says why when its own leg fails); that, and any other
	// handshake error, is handled below as the target's.
	if settings.hasProxy() {
		var stderr string
		if pc, ok := conn.(*proxyConn); ok {
			stderr = proxyStderr(pc.stderr.String())
		}
		if hostKeyTimedOut || (isConnClosed(err) && stderr != "") {
			pe := &ProxyError{TimedOut: hostKeyTimedOut, Stderr: stderr, Err: err}
			return proxyFailure(host, settings, timeout, pe)
		}
		if isConnClosed(err) {
			return targetClosed(host, settings, err)
		}
	}

	if hostKeyTimedOut {
		return serverSilent(host, settings.address(), timeout)
	}

	// Check for host key mismatch error (provides detailed suggestion)
	var hostKeyErr *HostKeyMismatchError
	if stderrors.As(err, &hostKeyErr) {
		// Wrap (not replace) so the original error is preserved for errors.As
		return errors.WrapWithCode(hostKeyErr, errors.ErrSSH,
			hostKeyErr.Error(),
			hostKeyErr.Suggestion())
	}

	// Build suggestion, with extra context if we found encrypted keys
	suggestion := suggestionForHandshakeError(err, settings, host)

	return errors.WrapWithCode(err, errors.ErrSSH,
		fmt.Sprintf("SSH handshake with '%s' didn't go through", host),
		suggestion)
}

// authTimeout is how long an alias has to authenticate once it's allowed
// to log in. It's longer than any dial timeout because the user may have to
// approve a key in an agent or touch a security key. Waiting longer is
// pointless: sshd's default LoginGraceTime hangs up after the same 2 minutes.
var authTimeout = 2 * time.Minute

// ErrAuthUnfinished is a dial whose server answered but whose authentication
// ran out of time, usually because an SSH agent is waiting for the user. The
// server hasn't refused any key.
var ErrAuthUnfinished = stderrors.New("authentication failed to finish")

// errHostKeyTimeout is a handshake that reached its limit before the server's
// host key arrived.
var errHostKeyTimeout = fmt.Errorf("no host key from the server: %w", os.ErrDeadlineExceeded)

// loginDenied distinguishes the caller's error from an SSH failure.
type loginDenied struct{ error }

// handshake checks every host key, including on rekey, but asks permission
// only once. A verified key ends the dial timeout. Waiting for permission
// uses none of the authentication timeout.
//
// Closing conn can't interrupt a signature waiting on an agent socket.
// The caller closes the agent on return, even if NewClientConn is still
// waiting for it.
func handshake(conn net.Conn, address string, config *ssh.ClientConfig, hostKeyLimit <-chan time.Time, mayLogIn func() error) (*ssh.Client, error) {
	answered := make(chan struct{})
	markAnswered := sync.OnceFunc(func() { close(answered) })
	decision := make(chan error, 1)
	waitForLogin := sync.OnceValue(func() error {
		markAnswered()
		return <-decision
	})
	watched := *config
	watched.HostKeyCallback = func(hostname string, remote net.Addr, key ssh.PublicKey) error {
		if err := config.HostKeyCallback(hostname, remote, key); err != nil {
			return err
		}
		return waitForLogin()
	}

	var client *ssh.Client
	var err error
	done := make(chan struct{})
	go func() {
		defer markAnswered() // wake a dial that failed before accepting a key
		defer close(done)
		client, err = newSSHClient(conn, address, &watched)
	}()

	if !endedBefore(answered, hostKeyLimit) {
		decision <- errHostKeyTimeout // a late key mustn't hold the handshake open
		return nil, errHostKeyTimeout
	}
	select {
	case <-done:
		return nil, err
	default:
	}
	if mayLogIn != nil {
		if err := mayLogIn(); err != nil {
			decision <- err
			return nil, &loginDenied{err}
		}
	}
	decision <- nil
	if !endedBefore(done, time.After(authTimeout)) {
		return nil, ErrAuthUnfinished
	}
	return client, err
}

func newSSHClient(conn net.Conn, address string, config *ssh.ClientConfig) (*ssh.Client, error) {
	c, chans, reqs, err := ssh.NewClientConn(conn, address, config)
	if err != nil {
		return nil, err
	}
	return ssh.NewClient(c, chans, reqs), nil
}

// endedBefore waits for a phase to end and reports whether it did so before
// limit fired. A phase that ended just as the limit fired counts as ended. A
// nil limit never fires.
func endedBefore(ended <-chan struct{}, limit <-chan time.Time) bool {
	select {
	case <-ended:
		return true
	case <-limit:
	}
	select {
	case <-ended:
		return true
	default:
		return false
	}
}

// serverSilent is a server that took the connection but sent no host key
// within the dial timeout: a frozen machine, or something other than sshd.
func serverSilent(host, address string, timeout time.Duration) error {
	return errors.WrapWithCode(
		fmt.Errorf("no SSH response from %s within %s: %w", address, timeout, os.ErrDeadlineExceeded),
		errors.ErrSSH,
		fmt.Sprintf("Timed out waiting for '%s' at %s to answer over SSH", host, address),
		"It accepted the connection, then said nothing. Check the machine isn't frozen and that this is its SSH port.")
}

// authUnfinished is a server that answered but didn't finish authenticating
// within authTimeout. The host is reachable, so the text avoids "timeout",
// which callers classify as an unreachable host.
func authUnfinished(host, address string) error {
	return errors.WrapWithCode(
		fmt.Errorf("%w: %s answered, but signing in took longer than %s", ErrAuthUnfinished, address, authTimeout),
		errors.ErrSSH,
		fmt.Sprintf("Authentication with '%s' didn't finish", host),
		fmt.Sprintf("Your SSH agent may be waiting for you. Look for an approval prompt or a security key to touch, then try again. To see where it stops: ssh -v %s", SSHCommandTarget(host)))
}

// OnFirstAnswer sets hooks before the client is shared. Exactly one runs:
// answered on the first output or exit status, or closed if Close comes first.
func (c *Client) OnFirstAnswer(answered, closed func()) {
	c.answered, c.closed = answered, closed
}

// Close closes the SSH connection.
func (c *Client) Close() error {
	if c.closed != nil {
		c.firstAnswer.Do(c.closed)
	}
	if c.Client == nil {
		return nil
	}
	return c.Client.Close()
}

// GetHost returns the original host/alias used to connect.
func (c *Client) GetHost() string {
	return c.Host
}

// GetAddress returns the resolved host:port address.
func (c *Client) GetAddress() string {
	return c.Address
}

// NewSession creates a new SSH session.
// This satisfies the SSHClient interface for liveness checks.
// Note: The exec methods use c.Client.NewSession() directly to get the full *ssh.Session.
func (c *Client) NewSession() (Session, error) {
	return c.Client.NewSession()
}

// SendRequest sends a global request on the SSH connection.
// This is a lightweight way to check connection liveness without the overhead
// of creating a new session (~100-200ms savings).
func (c *Client) SendRequest(name string, wantReply bool, payload []byte) (bool, []byte, error) {
	return c.Client.SendRequest(name, wantReply, payload)
}

// newSSHSession creates a new *ssh.Session for internal use by exec methods.
func (c *Client) newSSHSession() (*ssh.Session, error) {
	return c.Client.NewSession()
}

// sshSettings holds resolved SSH connection parameters.
type sshSettings struct {
	hostname       string
	port           string
	user           string
	identityFiles  []string // IdentityFile paths from SSH config, in order
	proxyCommand   string   // ProxyCommand from SSH config, if any
	jumpHosts      string   // ProxyJump from SSH config, if any and there's no ProxyCommand
	identityAgent  string   // IdentityAgent socket path from SSH config (if any)
	identitiesOnly bool     // IdentitiesOnly yes: offer only the host's identity files' keys
	encryptedKeys  []string // Keys that exist but are encrypted

	// agent is the SSH agent buildSSHConfig opened, or nil. Dial closes it.
	agent *agentSession

	hostKeyAlias     string        // HostKeyAlias from SSH config, lowercased as ssh does; "" for none
	ignoredAlias     string        // HostKeyAlias rr can't use (see canUseHostKeyAlias); "" for none
	hostKeyPolicy    hostKeyPolicy // StrictHostKeyChecking from SSH config
	userKnownHosts   []string      // UserKnownHostsFile paths; empty for none or /dev/null
	appendTo         string        // Where accept-new records keys: the first UserKnownHostsFile, "" for none
	globalKnownHosts []string      // GlobalKnownHostsFile paths
	knownHostsRead   []string      // Files buildSSHConfig checked host keys against, for errors
	// unsupportedKnownHosts is the first UserKnownHostsFile entry as written,
	// when rr skipped it (a % token, say). ssh would record new keys there,
	// so rr checks keys strictly rather than accept them and record nothing.
	unsupportedKnownHosts string
}

// hasProxy reports whether the connection goes through a ProxyJump or
// ProxyCommand rather than straight to the target.
func (s *sshSettings) hasProxy() bool {
	return s.proxyCommand != "" || s.jumpHosts != ""
}

// proxyDirective names the SSH config setting the proxy came from, for errors.
func (s *sshSettings) proxyDirective() string {
	if s.jumpHosts != "" {
		return "ProxyJump"
	}
	return "ProxyCommand"
}

// address returns the host:port string for dialing.
func (s *sshSettings) address() string {
	return net.JoinHostPort(s.hostname, s.port)
}

// defaultSSHPort is the port ssh connects to when nothing sets one. A
// known_hosts entry without a port means this one.
const defaultSSHPort = "22"

// knownHostsAddress returns the host:port string to look the host key up by.
// That's the HostKeyAlias when there is one. ssh looks an alias up without
// the port it connects to, which known_hosts writes the same as port 22.
func (s *sshSettings) knownHostsAddress() string {
	if s.hostKeyAlias == "" {
		return s.address()
	}
	return net.JoinHostPort(s.hostKeyAlias, defaultSSHPort)
}

// canUseHostKeyAlias reports whether rr can look a host key up by alias. The
// knownhosts package rewrites a name with a port or an IPv6 address in it, so
// rr would never find what ssh recorded under one.
func canUseHostKeyAlias(alias string) bool {
	return !strings.ContainsAny(alias, ":[")
}

// checksHostKey reports whether the host's key is checked at all.
func (s *sshSettings) checksHostKey() bool {
	return StrictHostKeyChecking && s.hostKeyPolicy != hostKeyIgnore
}

// checkUnderAlias makes check look host keys up by the host's HostKeyAlias.
// A mismatch still names the address dialed, which ssh-keyscan needs.
func (s *sshSettings) checkUnderAlias(check ssh.HostKeyCallback) ssh.HostKeyCallback {
	if s.hostKeyAlias == "" {
		return check
	}
	return func(hostname string, remote net.Addr, key ssh.PublicKey) error {
		err := check(s.knownHostsAddress(), remote, key)
		var mismatch *HostKeyMismatchError
		if stderrors.As(err, &mismatch) {
			mismatch.Hostname = hostname
			mismatch.HostKeyAlias = s.hostKeyAlias
		}
		return err
	}
}

// Target is a host's ssh entry split into its parts. User and Port are empty
// when the entry doesn't set them.
type Target struct {
	User string
	Host string // An SSH config alias, a hostname, or an IP address (IPv6 without brackets)
	Port string
}

// ParseTarget splits an ssh entry, [user@]host[:port]. An IPv6 address needs
// brackets to have a port ([::1]:2222); without them it's all address.
func ParseTarget(entry string) Target {
	dest, port := splitJumpPort(entry)
	target := Target{Host: dest, Port: port}
	if at := strings.LastIndex(dest, "@"); at != -1 {
		target.User, target.Host = dest[:at], dest[at+1:]
	}
	return target
}

// SSHArgs returns an ssh entry, [user@]host[:port], as arguments for ssh and
// ssh-copy-id, which don't read a port in the host.
func SSHArgs(entry string) []string {
	target := ParseTarget(entry)
	dest := target.Host
	if target.User != "" {
		dest = target.User + "@" + dest
	}
	if target.Port == "" {
		return []string{dest}
	}
	return []string{"-p", target.Port, dest}
}

// SSHCommandTarget is SSHArgs for a command in a message.
func SSHCommandTarget(entry string) string {
	return strings.Join(SSHArgs(entry), " ")
}

// resolveSSHSettings parses a host's ssh entry and resolves settings from
// ~/.ssh/config. As with ssh's command line, a user or port in the entry wins
// over the config's.
func resolveSSHSettings(entry string) *sshSettings {
	settings := &sshSettings{
		port:             defaultSSHPort,
		user:             currentUser(),
		userKnownHosts:   []string{defaultUserKnownHosts()},
		appendTo:         defaultUserKnownHosts(),
		globalKnownHosts: []string{defaultGlobalKnownHosts},
	}

	target := ParseTarget(entry)
	host := target.Host
	settings.hostname = host
	if target.Port != "" {
		settings.port = target.Port
	}
	if target.User != "" {
		settings.user = target.User
	} else if testUser := os.Getenv("RR_TEST_SSH_USER"); testUser != "" {
		// Test user override, for CI environments
		settings.user = testUser
	}

	// Try to load from SSH config
	sshConfigPath := filepath.Join(homeDir(), ".ssh", "config")

	// First, try to preprocess the config to handle Match directives
	// The kevinburke/ssh_config library doesn't support Match, so we need to
	// strip them out and only parse content before the first Match block
	content, matchLine, err := preprocessSSHConfig(sshConfigPath)
	if err != nil {
		// Config doesn't exist or can't be read, that's fine
		return settings
	}

	cfg, err := ssh_config.Decode(bytes.NewReader(content))
	if err != nil {
		// Decoding failed even after preprocessing, just return defaults
		return settings
	}

	// Track if we found any config for this host
	hostFound := false

	// Get hostname (could be different from alias)
	if hostname, _ := cfg.Get(host, "HostName"); hostname != "" {
		settings.hostname = hostname
		hostFound = true
	}

	// Get port
	if port, _ := cfg.Get(host, "Port"); port != "" {
		if target.Port == "" {
			settings.port = port
		}
		hostFound = true
	}

	// Get user
	if user, _ := cfg.Get(host, "User"); user != "" {
		if target.User == "" {
			settings.user = user
		}
		hostFound = true
	}

	// Get identity files. A host can list several, and with IdentitiesOnly
	// every one of them has to be offered, not just the first.
	identities, _ := cfg.GetAll(host, "IdentityFile")
	for _, identity := range identities {
		if identity == "" {
			continue
		}
		if path := expandPath(identity); !slices.Contains(settings.identityFiles, path) {
			settings.identityFiles = append(settings.identityFiles, path)
		}
		hostFound = true
	}

	// Get ProxyCommand. "none" turns off one set by an earlier block.
	if proxyCmd, _ := cfg.Get(host, "ProxyCommand"); proxyCmd != "" {
		if !strings.EqualFold(strings.TrimSpace(proxyCmd), "none") {
			settings.proxyCommand = proxyCmd
		}
		hostFound = true
	}

	if identitiesOnly, _ := cfg.Get(host, "IdentitiesOnly"); identitiesOnly != "" {
		v := strings.ToLower(strings.TrimSpace(identitiesOnly))
		settings.identitiesOnly = v == "yes" || v == "true"
		hostFound = true
	}

	// Get IdentityAgent (e.g. 1Password, YubiKey agent sockets)
	if identityAgent, _ := cfg.Get(host, "IdentityAgent"); identityAgent != "" {
		// Expand env vars first ($SSH_AUTH_SOCK), then tilde (~/)
		expanded := os.ExpandEnv(identityAgent)
		settings.identityAgent = expandPath(expanded)
		hostFound = true
	}

	// ProxyJump runs the system ssh to the jump host, as OpenSSH does. A
	// ProxyCommand set for the host wins.
	if settings.proxyCommand == "" {
		if proxyJump, _ := cfg.Get(host, "ProxyJump"); proxyJump != "" {
			settings.jumpHosts = proxyJumpValue(proxyJump)
			hostFound = true
		}
	}

	// Host key settings, so a host ssh connects to without a known_hosts
	// entry (a Lima VM's StrictHostKeyChecking no) connects in rr too.
	if strict, _ := cfg.Get(host, "StrictHostKeyChecking"); strict != "" {
		settings.hostKeyPolicy = parseHostKeyPolicy(strict, host)
		hostFound = true
	}
	if alias, _ := cfg.Get(host, "HostKeyAlias"); alias != "" {
		if canUseHostKeyAlias(alias) {
			settings.hostKeyAlias = strings.ToLower(alias) // as ssh does
		} else {
			settings.ignoredAlias = alias
		}
		hostFound = true
	}
	if settings.ignoredAlias != "" && settings.checksHostKey() {
		warnOnce("alias:"+host+":"+settings.ignoredAlias, fmt.Sprintf(
			"HostKeyAlias %s for '%s' in ~/.ssh/config has a port or an IPv6 address in it, which rr can't look up as ssh does; "+
				"rr checks the host's key under its address instead. Use an alias without a port or brackets",
			settings.ignoredAlias, host))
	}
	if userFiles, _ := cfg.Get(host, "UserKnownHostsFile"); userFiles != "" {
		settings.userKnownHosts, settings.appendTo, settings.unsupportedKnownHosts =
			knownHostsPaths(userFiles, "UserKnownHostsFile")
		hostFound = true
	}
	if globalFiles, _ := cfg.Get(host, "GlobalKnownHostsFile"); globalFiles != "" {
		settings.globalKnownHosts, _, _ = knownHostsPaths(globalFiles, "GlobalKnownHostsFile")
		hostFound = true
	}

	// Only warn about Match block if host wasn't found - it might be defined after the Match
	if matchLine > 0 && !hostFound {
		matchWarningOnce.Do(func() {
			emitWarning(fmt.Sprintf(
				"Host '%s' not found in SSH config (config has a Match block at line %d that may hide later entries). "+
					"If this host is defined after line %d, move it earlier in ~/.ssh/config.",
				host, matchLine, matchLine))
		})
	}

	return settings
}

// StrictHostKeyChecking controls host key verification behavior.
// When true (default), host keys are verified as each host's ssh_config
// settings say (StrictHostKeyChecking, UserKnownHostsFile,
// GlobalKnownHostsFile). When false, host key verification is skipped for
// every host (insecure, for CI/automation); it wins over ssh_config.
var StrictHostKeyChecking = true

// buildSSHConfig creates an SSH client config with authentication methods.
// It also populates settings.encryptedKeys with any keys that exist but are encrypted.
func buildSSHConfig(settings *sshSettings) (*ssh.ClientConfig, error) {
	return buildSSHConfigContext(context.Background(), settings)
}

func buildSSHConfigContext(ctx context.Context, settings *sshSettings) (*ssh.ClientConfig, error) {
	var authMethods []ssh.AuthMethod

	// Key files are collected into one publickey method with the agent's
	// keys (below), not added as methods of their own: x/crypto/ssh tries
	// only the first publickey method, so a key file listed after an agent
	// that doesn't hold the host's key would never be offered.
	var fileSigners []ssh.Signer

	// Helper to try loading a key and track encrypted keys
	tryKeyFile := func(keyPath string) {
		signer, err := keyFileSigner(keyPath)
		if err != nil {
			var encErr *EncryptedKeyError
			if stderrors.As(err, &encErr) {
				settings.encryptedKeys = append(settings.encryptedKeys, keyPath)
			}
			// Other errors (file not found, etc.) are silently ignored
			return
		}
		fileSigners = append(fileSigners, signer)
	}

	// Check for test key override (for CI environments)
	// When set, ONLY use this key - do NOT fall back to agent or other keys
	testKey := os.Getenv("RR_TEST_SSH_KEY")
	if testKey != "" {
		keyAuth, err := keyFileAuth(testKey)
		if err != nil {
			return nil, errors.WrapWithCode(err, errors.ErrSSH,
				fmt.Sprintf("failed to load RR_TEST_SSH_KEY: %s", testKey),
				"Check that the key file exists and is valid")
		}
		authMethods = append(authMethods, keyAuth)
	} else {
		// Normal mode: try multiple auth methods
		defaultKeys := []string{
			filepath.Join(homeDir(), ".ssh", "id_ed25519"),
			filepath.Join(homeDir(), ".ssh", "id_rsa"),
			filepath.Join(homeDir(), ".ssh", "id_ecdsa"),
		}

		// Try SSH agent first (most common and convenient). With
		// IdentitiesOnly, only the agent keys matching the host's identity
		// files are offered: every other key counts against the server's
		// MaxAuthTries, and an agent with a handful of keys can use them up
		// before the right one is tried.
		var agentSocket string
		var fromAgent func() ([]ssh.Signer, error)
		settings.agent = openAgent(ctx, settings.identityAgent)
		if settings.agent != nil {
			agentSocket, fromAgent = settings.agent.socket, settings.agent.signers
		}
		if fromAgent != nil && settings.identitiesOnly {
			identities := defaultKeys
			if len(settings.identityFiles) > 0 {
				identities = settings.identityFiles
			}
			allowed := identityPublicKeys(identities)
			if len(allowed) == 0 {
				warnOnce("idonly:"+settings.hostname, fmt.Sprintf(
					"IdentitiesOnly is set for %s but none of its identity files could be read (%s); no agent keys will be offered",
					settings.hostname, strings.Join(identities, ", ")))
			}
			fromAgent = onlySigners(fromAgent, allowed)
		}

		// Try the identity files from SSH config
		for _, keyPath := range settings.identityFiles {
			tryKeyFile(keyPath)
		}

		// Try default key files, unless IdentitiesOnly limits auth to the
		// host's own IdentityFiles.
		for _, keyPath := range defaultKeys {
			if slices.Contains(settings.identityFiles, keyPath) || (settings.identitiesOnly && len(settings.identityFiles) > 0) {
				continue // Already tried this one, or not this host's key
			}
			tryKeyFile(keyPath)
		}

		if fromAgent != nil || len(fileSigners) > 0 {
			authMethods = append(authMethods, ssh.PublicKeysCallback(combinedSigners(agentSocket, fromAgent, fileSigners)))
		}
	}

	if len(authMethods) == 0 {
		msg := "No SSH auth methods available"
		suggestion := "Check your keys are loaded: ssh-add -l"

		if len(settings.encryptedKeys) > 0 {
			msg = fmt.Sprintf("Found SSH key(s) but they're encrypted: %s", strings.Join(settings.encryptedKeys, ", "))
			var sb strings.Builder
			sb.WriteString("Add your key(s) to the agent:\n")
			for _, key := range settings.encryptedKeys {
				if runtime.GOOS == "darwin" {
					sb.WriteString(fmt.Sprintf("  ssh-add --apple-use-keychain %s\n", key))
				} else {
					sb.WriteString(fmt.Sprintf("  ssh-add %s\n", key))
				}
			}
			sb.WriteString("\nNot sure which key? Check with: ssh -v " + settings.hostname)
			suggestion = sb.String()
		}

		return nil, errors.New(errors.ErrSSH, msg, suggestion)
	}

	// Determine host key callback
	var hostKeyCallback ssh.HostKeyCallback
	var hostKeyAlgorithms []string
	if settings.checksHostKey() {
		files, err := loadKnownHosts(settings.userKnownHosts, settings.globalKnownHosts)
		if err != nil {
			return nil, err
		}
		settings.knownHostsRead = files
		// accept-new with a first UserKnownHostsFile rr can't expand would
		// accept every unknown key and record none of them, so each
		// connection would trust whatever key it was shown. Check strictly.
		policy := settings.hostKeyPolicy
		if policy == hostKeyAcceptNew && settings.unsupportedKnownHosts != "" {
			policy = hostKeyStrict
		}
		checkHostKey, err := createHostKeyCallback(files, policy, settings.appendTo)
		if err != nil {
			return nil, errors.WrapWithCode(err, errors.ErrSSH,
				"Couldn't load known_hosts", "Check the files exist and are readable: "+strings.Join(files, ", "))
		}
		hostKeyCallback = settings.checkUnderAlias(checkHostKey)
		hostKeyAlgorithms = knownHostKeyAlgorithms(files, settings.knownHostsAddress())
	} else {
		// The --no-strict-host-key-checking flag, or StrictHostKeyChecking no
		// for this host in ~/.ssh/config.
		hostKeyCallback = ssh.InsecureIgnoreHostKey() //nolint:gosec // User explicitly disabled host key checking
	}

	return &ssh.ClientConfig{
		User:              settings.user,
		Auth:              authMethods,
		HostKeyCallback:   hostKeyCallback,
		HostKeyAlgorithms: hostKeyAlgorithms,
		Timeout:           10 * time.Second,
	}, nil
}

// agentListTimeout is how long an SSH agent has to list its keys. That takes
// milliseconds unless the agent is stuck, or busy with a prompt.
var agentListTimeout = 10 * time.Second

// agentSession is one dial's connection to an SSH agent. Dials don't share
// one, because an agent answers a connection's requests in order: a signature
// waiting for approval would hold up every other dial, and giving up on it
// would cut theirs off.
type agentSession struct {
	socket     string // names the agent in warnings
	conn       net.Conn
	signers    func() ([]ssh.Signer, error)
	stopCancel func() bool
}

// openAgentConns are the connections of agent sessions not yet closed.
var (
	openAgentConns   = map[net.Conn]struct{}{}
	openAgentConnsMu sync.Mutex
)

// sshAgentAuth returns an auth method using the SSH agent if available.
// If identityAgent is set, it uses that socket path instead of SSH_AUTH_SOCK.
// If identityAgent is "none", agent auth is explicitly disabled.
func sshAgentAuth(identityAgent string) ssh.AuthMethod {
	session := openAgent(context.Background(), identityAgent)
	if session == nil {
		return nil
	}
	return ssh.PublicKeysCallback(session.signers)
}

// openAgent connects to the agent at identityAgent, or at SSH_AUTH_SOCK when
// that's empty. It returns nil when there's no usable agent or it holds no
// keys: an empty agent causes auth failures when placed before other methods.
// An agent that doesn't list its keys in time is skipped with a warning, so
// the host's key files still get their turn. The caller closes the session.
func openAgent(ctx context.Context, identityAgent string) *agentSession {
	socket := identityAgent
	if socket == "none" {
		return nil
	}
	if socket == "" {
		socket = os.Getenv("SSH_AUTH_SOCK")
	}
	if socket == "" {
		return nil
	}

	dialer := net.Dialer{Timeout: agentListTimeout}
	conn, err := dialer.DialContext(ctx, "unix", socket)
	if err != nil {
		return nil
	}
	openAgentConnsMu.Lock()
	openAgentConns[conn] = struct{}{}
	openAgentConnsMu.Unlock()
	// An alias can lose while listing keys or while waiting for a signature.
	session := &agentSession{
		socket: socket, conn: conn, signers: agent.NewClient(conn).Signers,
		stopCancel: context.AfterFunc(ctx, func() { conn.Close() }),
	}

	limit := time.AfterFunc(agentListTimeout, func() { conn.Close() })
	signers, err := session.signers()
	if !limit.Stop() {
		warnOnce("agent-list:"+socket, fmt.Sprintf(
			"The SSH agent at %s didn't list its keys within %s, maybe because it's waiting for you to approve something; trying key files only", socket, agentListTimeout))
		session.close()
		return nil
	}
	if err != nil || len(signers) == 0 {
		session.close()
		return nil
	}
	return session
}

// close hangs up on the agent, which fails any request still waiting on it.
func (s *agentSession) close() {
	openAgentConnsMu.Lock()
	delete(openAgentConns, s.conn)
	openAgentConnsMu.Unlock()
	if s.stopCancel() {
		s.conn.Close()
	}
}

// CloseAgent closes the SSH agent connections of dials still in progress.
// This should be called when the application is shutting down.
func CloseAgent() {
	openAgentConnsMu.Lock()
	defer openAgentConnsMu.Unlock()
	for conn := range openAgentConns {
		conn.Close()
	}
	clear(openAgentConns)
}

// identityPublicKeys returns the public keys of the given identity files,
// read from each one's .pub file, or else from the private key itself. An
// encrypted OpenSSH key still carries its public key unencrypted, so it
// counts even without a .pub; that's the key an IdentitiesOnly host most
// likely has in the agent. A file whose key can't be read is left out, as
// OpenSSH leaves it out.
func identityPublicKeys(paths []string) [][]byte {
	var keys [][]byte
	for _, path := range paths {
		if data, err := os.ReadFile(path + ".pub"); err == nil {
			if pub, _, _, _, err := ssh.ParseAuthorizedKey(data); err == nil {
				keys = append(keys, pub.Marshal())
				continue
			}
		}
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		// The IdentityFile may be the public key itself, with the private
		// key only in the agent (1Password's setup).
		if pub, _, _, _, err := ssh.ParseAuthorizedKey(data); err == nil {
			keys = append(keys, pub.Marshal())
			continue
		}
		signer, err := ssh.ParsePrivateKey(data)
		if err == nil {
			keys = append(keys, signer.PublicKey().Marshal())
			continue
		}
		var passErr *ssh.PassphraseMissingError
		if stderrors.As(err, &passErr) && passErr.PublicKey != nil {
			keys = append(keys, passErr.PublicKey.Marshal())
		}
	}
	return keys
}

// combinedSigners offers the agent's keys first, then the key files' that
// the agent doesn't already hold: offering a key twice spends another of the
// server's MaxAuthTries for nothing. An agent that can't list its keys is
// skipped with a warning (agentSocket names it) rather than failing auth, so
// the key files still get their turn.
func combinedSigners(agentSocket string, fromAgent func() ([]ssh.Signer, error), files []ssh.Signer) func() ([]ssh.Signer, error) {
	return func() ([]ssh.Signer, error) {
		var all []ssh.Signer
		if fromAgent != nil {
			agentKeys, err := fromAgent()
			if err != nil {
				warnOnce("agent:"+agentSocket, fmt.Sprintf(
					"Couldn't list the keys in the SSH agent at %s (%v); trying key files only", agentSocket, err))
			}
			all = append(all, agentKeys...)
		}
		inAgent := len(all)
		for _, f := range files {
			pub := f.PublicKey().Marshal()
			if !slices.ContainsFunc(all[:inAgent], func(s ssh.Signer) bool { return bytes.Equal(pub, s.PublicKey().Marshal()) }) {
				all = append(all, f)
			}
		}
		return all, nil
	}
}

// onlySigners narrows an agent's keys to those in allowed (marshaled public
// keys), for IdentitiesOnly. A certificate counts as its key, as in OpenSSH,
// so an agent-held certificate is offered for its identity.
func onlySigners(signers func() ([]ssh.Signer, error), allowed [][]byte) func() ([]ssh.Signer, error) {
	return func() ([]ssh.Signer, error) {
		all, err := signers()
		if err != nil {
			return nil, err
		}
		var kept []ssh.Signer
		for _, s := range all {
			pub := s.PublicKey()
			if cert, ok := pub.(*ssh.Certificate); ok {
				pub = cert.Key
			}
			if slices.ContainsFunc(allowed, func(k []byte) bool { return bytes.Equal(k, pub.Marshal()) }) {
				kept = append(kept, s)
			}
		}
		return kept, nil
	}
}

// keyFileAuth returns an auth method using a private key file.
// Returns EncryptedKeyError if the key requires a passphrase.
func keyFileAuth(keyPath string) (ssh.AuthMethod, error) {
	signer, err := keyFileSigner(keyPath)
	if err != nil {
		return nil, err
	}
	return ssh.PublicKeys(signer), nil
}

// keyFileSigner loads the private key at keyPath, paired with its
// certificate (keyPath-cert.pub) when there is one.
func keyFileSigner(keyPath string) (ssh.Signer, error) {
	key, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, err
	}

	signer, err := ssh.ParsePrivateKey(key)
	if err != nil {
		// Check if key is encrypted (requires passphrase)
		// This can be detected either from the error message or by checking PEM headers
		if strings.Contains(err.Error(), "encrypted") ||
			strings.Contains(err.Error(), "passphrase") ||
			isEncryptedPEM(key) {
			return nil, &EncryptedKeyError{Path: keyPath}
		}
		return nil, err
	}

	// Check for an accompanying SSH certificate file (e.g. id_ed25519-cert.pub).
	// If found, combine it with the private key for certificate-based auth.
	certPath := keyPath + "-cert.pub"
	if certData, err := os.ReadFile(certPath); err == nil {
		pubKey, _, _, _, parseErr := ssh.ParseAuthorizedKey(certData)
		if parseErr != nil {
			emitWarning(fmt.Sprintf("Found certificate %s but couldn't parse it: %v", certPath, parseErr))
		} else if cert, ok := pubKey.(*ssh.Certificate); !ok {
			emitWarning(fmt.Sprintf("Found %s but it's not a certificate", certPath))
		} else if certSigner, certErr := ssh.NewCertSigner(cert, signer); certErr != nil {
			emitWarning(fmt.Sprintf("Found certificate %s but couldn't use it: %v", certPath, certErr))
		} else {
			return certSigner, nil
		}
	}

	return signer, nil
}

// Helper functions

func homeDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return os.Getenv("HOME")
	}
	return home
}

func currentUser() string {
	if user := os.Getenv("USER"); user != "" {
		return user
	}
	return "root"
}

func expandPath(path string) string {
	if strings.HasPrefix(path, "~/") {
		return filepath.Join(homeDir(), path[2:])
	}
	return path
}

func suggestionForDialError(err error) string {
	errStr := err.Error()
	if strings.Contains(errStr, "connection refused") {
		return "Check if SSH is running, or if the host is on a different network"
	}
	if strings.Contains(errStr, "no route to host") || strings.Contains(errStr, "network is unreachable") {
		return "Host may be offline or on a different network"
	}
	if strings.Contains(errStr, "timeout") || strings.Contains(errStr, "i/o timeout") {
		return "Check if host is powered on and reachable from this network"
	}
	return "Check network connectivity to this host"
}

// proxyFailure turns a connection that failed in its ProxyJump or
// ProxyCommand into an error naming the jump host (or ProxyCommand), with
// what the proxy printed as the cause and a way to check each leg.
func proxyFailure(host string, settings *sshSettings, timeout time.Duration, pe *ProxyError) error {
	pe.Host = host
	pe.Directive = settings.proxyDirective()
	pe.JumpHost = settings.jumpHosts

	waited := ""
	if timeout > 0 {
		waited = " within " + timeout.String()
	}

	if pe.JumpHost != "" {
		check := fmt.Sprintf("Check the jump host on its own (%s), then that it can reach %s, the address rr got for '%s' from that entry and ~/.ssh/config.",
			jumpCheckCommand(pe.JumpHost), settings.address(), host)
		if pe.TimedOut {
			return errors.WrapWithCode(pe, errors.ErrSSH,
				fmt.Sprintf("Timed out reaching '%s' through jump host '%s'", host, pe.JumpHost),
				"Nothing answered"+waited+". "+check)
		}
		return errors.WrapWithCode(pe, errors.ErrSSH,
			fmt.Sprintf("Couldn't reach '%s' through jump host '%s'", host, pe.JumpHost),
			check)
	}

	check := fmt.Sprintf("Check the ProxyCommand for '%s' in ~/.ssh/config, then try: ssh %s", ParseTarget(host).Host, SSHCommandTarget(host))
	if pe.TimedOut {
		return errors.WrapWithCode(pe, errors.ErrSSH,
			fmt.Sprintf("Timed out reaching '%s' through its ProxyCommand", host),
			"Nothing answered"+waited+". "+check)
	}
	return errors.WrapWithCode(pe, errors.ErrSSH,
		fmt.Sprintf("Couldn't reach '%s' through its ProxyCommand", host),
		check)
}

// targetClosed is a connection through a proxy that the target hung up on
// before the SSH handshake finished: the proxy got there, so it isn't at fault.
func targetClosed(host string, settings *sshSettings, err error) error {
	return errors.WrapWithCode(err, errors.ErrSSH,
		fmt.Sprintf("'%s' closed the connection before the SSH handshake", host),
		fmt.Sprintf("The %s reached %s, but its SSH server hung up. Check sshd is running there and isn't refusing this connection (MaxStartups, fail2ban, hosts.deny), then try: ssh %s",
			settings.proxyDirective(), settings.address(), SSHCommandTarget(host)))
}

// proxyStartFailure is a proxy process that couldn't be started, so nothing
// was dialed. For a ProxyJump that's the system ssh missing.
func proxyStartFailure(host string, settings *sshSettings, startErr *proxyStartError) error {
	if settings.jumpHosts != "" {
		return errors.WrapWithCode(startErr, errors.ErrSSH,
			fmt.Sprintf("Couldn't run ssh to reach '%s' through jump host '%s'", host, settings.jumpHosts),
			"rr runs the system ssh for ProxyJump. Install the OpenSSH client and make sure ssh is on PATH, or set a ProxyCommand for the host in ~/.ssh/config.")
	}
	return errors.WrapWithCode(startErr, errors.ErrSSH,
		fmt.Sprintf("Couldn't run the ProxyCommand for '%s'", host),
		"rr runs ProxyCommand with sh. Make sure sh is on PATH.")
}

// isConnClosed reports whether a handshake error is the connection going
// away under it: the proxy exited, or the server hung up.
func isConnClosed(err error) bool {
	if stderrors.Is(err, io.EOF) || stderrors.Is(err, io.ErrUnexpectedEOF) ||
		stderrors.Is(err, net.ErrClosed) || stderrors.Is(err, os.ErrClosed) {
		return true
	}
	s := err.Error()
	return strings.HasSuffix(s, ": EOF") || strings.Contains(s, "file already closed") ||
		strings.Contains(s, "broken pipe") || strings.Contains(s, "use of closed")
}

// jumpCheckCommand is the ssh command that connects to the last jump host in
// a ProxyJump value, through any before it.
func jumpCheckCommand(jumpHosts string) string {
	hops := strings.Split(jumpHosts, ",")
	for i := range hops {
		hops[i] = strings.TrimSpace(hops[i])
	}
	parts := []string{"ssh"}
	if len(hops) > 1 {
		parts = append(parts, "-J", strings.Join(hops[:len(hops)-1], ","))
	}
	if dest, port := splitJumpPort(hops[len(hops)-1]); port != "" {
		parts = append(parts, "-p", port, dest)
	} else {
		parts = append(parts, dest)
	}
	return strings.Join(parts, " ")
}

func suggestionForHandshakeError(err error, settings *sshSettings, host string) string {
	errStr := err.Error()
	encryptedKeys := settings.encryptedKeys
	if strings.Contains(errStr, "unable to authenticate") || strings.Contains(errStr, "no supported methods") {
		// If we found encrypted keys, suggest adding them to the agent
		if len(encryptedKeys) > 0 {
			var sb strings.Builder
			sb.WriteString("Your key(s) are encrypted. Add them to the agent:\n")
			for _, key := range encryptedKeys {
				if runtime.GOOS == "darwin" {
					sb.WriteString(fmt.Sprintf("  ssh-add --apple-use-keychain %s\n", key))
				} else {
					sb.WriteString(fmt.Sprintf("  ssh-add %s\n", key))
				}
			}
			sb.WriteString("\nNot sure which key? Check with: ssh -v " + SSHCommandTarget(host))
			return sb.String()
		}
		return "Auth failed. Check your keys are loaded: ssh-add -l"
	}
	if strings.Contains(errStr, "host key") || strings.Contains(errStr, "knownhosts:") {
		return unknownHostKeySuggestion(settings, host)
	}
	return "Something went wrong during SSH setup. Try: ssh " + SSHCommandTarget(host)
}

// unknownHostKeySuggestion explains an unknown host key in terms of the
// host's own settings: which files rr checked, and a fix that works with
// them. Accepting the key with ssh only helps when the host has a real
// known_hosts file; with /dev/null ssh would record it nowhere.
func unknownHostKeySuggestion(settings *sshSettings, entry string) string {
	host := ParseTarget(entry).Host // as a Host block in ~/.ssh/config matches it
	acceptKey := "ssh -o StrictHostKeyChecking=accept-new " + SSHCommandTarget(entry) + " exit"
	configFix := fmt.Sprintf("To have rr record new host keys itself, set StrictHostKeyChecking accept-new for '%s' in ~/.ssh/config.", host)
	checked := "no known_hosts file"
	if len(settings.knownHostsRead) > 0 {
		checked = strings.Join(settings.knownHostsRead, ", ")
	}
	if settings.unsupportedKnownHosts != "" {
		// ssh would record the key in the file rr skipped, where rr won't
		// find it, so neither ssh nor accept-new helps here. Only under
		// accept-new did rr pass up accepting the key, so only then say so.
		strict := ""
		if settings.hostKeyPolicy == hostKeyAcceptNew {
			strict = ", and it checks keys strictly rather than accept ones it can't record"
		}
		return fmt.Sprintf("Host key not trusted. The first UserKnownHostsFile for '%s', %s, is a path rr can't use (it uses %% tokens, an unset variable, or isn't absolute), "+
			"so rr checked %s%s. "+
			"List a plain path such as ~/.ssh/known_hosts first in UserKnownHostsFile for '%s' in ~/.ssh/config, then accept the key once: %s",
			host, settings.unsupportedKnownHosts, checked, strict, host, acceptKey)
	}
	// ssh records new keys only in the first UserKnownHostsFile, so with
	// /dev/null first, accepting the key with ssh records it nowhere.
	if settings.appendTo == "" {
		return fmt.Sprintf("Host key not trusted. '%s' has UserKnownHostsFile none or /dev/null first, so rr checked %s and has nowhere to record the key. "+
			"Set StrictHostKeyChecking no for '%s' in ~/.ssh/config to skip the check (as for a local VM), or point UserKnownHostsFile at a real file.",
			host, checked, host)
	}
	if len(settings.knownHostsRead) == 0 {
		checked = strings.Join(settings.userKnownHosts, ", ")
	}
	if settings.ignoredAlias != "" {
		// ssh would record the key under the alias, where rr won't find it.
		return fmt.Sprintf("Host key not trusted: rr checked %s under the host's address, because it can't use HostKeyAlias %s. "+
			"Change HostKeyAlias for '%s' in ~/.ssh/config to a name without a port or brackets, then accept the key once: %s",
			checked, settings.ignoredAlias, host, acceptKey)
	}
	name := "this host"
	if settings.hostKeyAlias != "" {
		name = fmt.Sprintf("'%s' (its HostKeyAlias)", settings.hostKeyAlias)
	}
	return fmt.Sprintf("Host key not trusted: rr checked %s and found no key for %s. Accept the key once: %s\n%s",
		checked, name, acceptKey, configFix)
}

// EncryptedKeyError is returned when an SSH key requires a passphrase.
type EncryptedKeyError struct {
	Path string
}

func (e *EncryptedKeyError) Error() string {
	return fmt.Sprintf("SSH key at %s is encrypted (passphrase protected)", e.Path)
}

// HostKeyMismatchError provides helpful context when known_hosts verification fails.
type HostKeyMismatchError struct {
	Hostname     string // The address dialed
	HostKeyAlias string // HostKeyAlias from SSH config, the host's name in known_hosts; "" for the address
	ReceivedType string
	KnownHosts   string
	Want         []knownhosts.KnownKey
}

func (e *HostKeyMismatchError) Error() string {
	name := e.Hostname
	if e.HostKeyAlias != "" {
		name += " (HostKeyAlias " + e.HostKeyAlias + ")"
	}
	return fmt.Sprintf("host key mismatch for %s: server sent %s key", name, e.ReceivedType)
}

// Suggestion returns actionable steps to fix the host key mismatch. The
// commands name the known_hosts file holding the old key, and the host as
// known_hosts writes it ([host]:port for a port other than 22, or its
// HostKeyAlias). ssh-keyscan always gets the real address, because it doesn't
// read ~/.ssh/config, so with an alias its output is renamed to match.
func (e *HostKeyMismatchError) Suggestion() string {
	host, port := e.Hostname, defaultSSHPort
	// Split off the port if present (e.g., "host:2222" -> "host", "2222")
	if h, p, err := net.SplitHostPort(host); err == nil {
		host, port = h, p
	}
	file := e.KnownHosts
	if len(e.Want) > 0 && e.Want[0].Filename != "" {
		file = e.Want[0].Filename
	}
	entry, keyscanPort, rename := host, "", ""
	if port != defaultSSHPort {
		entry = fmt.Sprintf("'[%s]:%s'", host, port)
		keyscanPort = "-p " + port + " "
	}
	if e.HostKeyAlias != "" {
		entry = util.ShellQuote(e.HostKeyAlias)
		// Comment lines are dropped: some versions print the banner as one.
		rename = fmt.Sprintf(" | awk -v name=%s '/^[^#]/ {print name, $2, $3}'", entry)
	}

	var wantTypes []string
	for _, k := range e.Want {
		wantTypes = append(wantTypes, k.Key.Type())
	}
	wantStr := "unknown"
	if len(wantTypes) > 0 {
		wantStr = strings.Join(wantTypes, ", ")
	}

	return fmt.Sprintf(
		"The server's host key doesn't match what's in %s.\n"+
			"  Known types: %s\n"+
			"  Server sent: %s\n\n"+
			"  If the host was reinstalled or its key rotated, remove the old entry:\n"+
			"    ssh-keygen -R %s -f %s\n\n"+
			"  Then add its current keys:\n"+
			"    ssh-keyscan %s-t rsa,ecdsa,ed25519 %s%s >> %s",
		file, wantStr, e.ReceivedType, entry, file, keyscanPort, host, rename, file)
}

// preprocessSSHConfig reads the SSH config and strips out Match blocks.
// Match blocks are not supported by the ssh_config library, so we skip them
// but continue parsing Host blocks that come after.
// Returns the line number of the first Match directive found (0 if none).
func preprocessSSHConfig(configPath string) ([]byte, int, error) {
	content, err := os.ReadFile(configPath)
	if err != nil {
		return nil, 0, err
	}

	lines := strings.Split(string(content), "\n")
	var result []string
	matchLine := 0
	inMatchBlock := false

	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		lower := strings.ToLower(trimmed)

		// Match directive starts a block we need to skip
		if strings.HasPrefix(lower, "match ") {
			if matchLine == 0 {
				matchLine = i + 1 // Record first Match line (1-indexed)
			}
			inMatchBlock = true
			continue
		}

		// Host directive ends a Match block
		if strings.HasPrefix(lower, "host ") {
			inMatchBlock = false
		}

		// Skip lines inside Match blocks
		if inMatchBlock {
			continue
		}

		result = append(result, line)
	}

	return []byte(strings.Join(result, "\n")), matchLine, nil
}

// isEncryptedPEM checks if PEM data contains encryption markers.
func isEncryptedPEM(data []byte) bool {
	return bytes.Contains(data, []byte("ENCRYPTED")) ||
		bytes.Contains(data, []byte("Proc-Type: 4,ENCRYPTED"))
}

// knownHostKeyAlgorithms returns the host key algorithms to offer for
// address: those of the keys known_hosts has for it, as OpenSSH orders them.
// Otherwise the server picks from Go's default order, and a host known only
// by its ed25519 key (what `ssh` records) fails as a mismatch when the server
// offers ecdsa first. Nil when known_hosts has no key for the address, which
// leaves the default order.
func knownHostKeyAlgorithms(files []string, address string) []string {
	if len(files) == 0 {
		return nil
	}
	callback, err := knownhosts.New(files...)
	if err != nil {
		return nil
	}
	// A key no host has: the lookup fails and lists the keys it wanted.
	probe, err := ssh.NewPublicKey(ed25519.PublicKey(make([]byte, ed25519.PublicKeySize)))
	if err != nil {
		return nil
	}
	var keyErr *knownhosts.KeyError
	if !stderrors.As(callback(address, proxyAddr{addr: address}, probe), &keyErr) {
		return nil
	}
	var algos []string
	seen := map[string]bool{}
	for _, known := range keyErr.Want {
		keyType := known.Key.Type()
		names := []string{keyType}
		if keyType == ssh.KeyAlgoRSA {
			names = []string{ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSA}
		}
		for _, name := range names {
			if !seen[name] {
				seen[name] = true
				algos = append(algos, name)
			}
		}
	}
	return algos
}
