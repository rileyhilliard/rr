package sync

import (
	"bufio"
	"context"
	"crypto/sha256"
	stderrors "errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/util"
	"github.com/rileyhilliard/rr/pkg/sshutil"
)

// answerLimit is how long a host gets to answer a sync's own short commands.
// rsync has keepAliveOptions instead. A var so tests can shorten it.
var answerLimit = host.AnswerLimit

// keepAliveOptions end rsync's ssh once the host has left four checks in a row
// unanswered, about a minute in all. Without them a sync to a host that froze or
// dropped off the network waits until TCP gives up, which can take hours. A slow
// transfer isn't cut off: sshd answers the checks however busy rsync is. The
// checks start after the login, so ConnectTimeout covers what comes before.
const keepAliveOptions = "-o ConnectTimeout=60 -o ServerAliveInterval=15 -o ServerAliveCountMax=4"

// controlSocketDir is the directory for SSH ControlMaster sockets.
// Uses /tmp with per-user namespacing to keep paths short (macOS has a 104-byte
// Unix socket path limit, and os.TempDir() returns long /var/folders/... paths).
var controlSocketDir = fmt.Sprintf("/tmp/rr-ssh-%d", os.Getuid())

// SSHConfigFile can be set to use a custom SSH config file for rsync.
// If empty, uses the default SSH config. Useful for testing with custom
// host configurations.
var SSHConfigFile string

// controlSocketKeyBytes is how much of the hash controlOptions adds to the
// socket name: enough that two destinations won't collide, and short enough
// for the path limit.
const controlSocketKeyBytes = 6

// unsharedConnection makes each rsync connect on its own. It's for when rr
// can't tell which directory it's in, so a socket could be another project's.
const unsharedConnection = "-o ControlMaster=no -o ControlPath=none"

// controlOptions returns the ssh options that reuse one connection across
// the rsyncs to a host's ssh entry. A shared socket decides which machine
// rsync reaches, so its name covers everything that can pick the machine: %C
// is ssh's hash of the host, port, user and jump host, and rr adds the entry
// and the working directory, because a ProxyCommand sees both and isn't in %C.
// The directory counts both as named and with symlinks resolved: a
// ProxyCommand can use either, and a link can be pointed at another project.
//
// The path stays under macOS's 104-byte limit with the 17 characters ssh
// appends while creating the socket.
func controlOptions(entry string) string {
	workDir, err := os.Getwd()
	if err != nil {
		return unsharedConnection
	}
	resolvedDir, err := filepath.EvalSymlinks(workDir)
	if err != nil {
		return unsharedConnection
	}
	key := sha256.Sum256([]byte(workDir + "\x00" + resolvedDir + "\x00" + entry))
	return fmt.Sprintf("-o ControlMaster=auto -o ControlPath=%s/%%C-%x -o ControlPersist=60",
		controlSocketDir, key[:controlSocketKeyBytes])
}

// buildSSHCmd returns the SSH command string for rsync's -e flag, for the
// host's ssh entry (conn.Alias). Sync and pull both use it, so they reach the
// same machine over the same connection.
//
// It includes ControlMaster for connection reuse and loads the user's SSH config
// so rsync inherits ProxyCommand, IdentityFile, and other host-specific settings.
// A port in the entry goes here because an rsync path can't hold one.
func buildSSHCmd(entry string) string {
	cmd := fmt.Sprintf("ssh %s -o BatchMode=yes %s", controlOptions(entry), keepAliveOptions)
	if port := sshutil.ParseTarget(entry).Port; port != "" {
		cmd += " -p " + port
	}
	// --no-strict-host-key-checking let rr's own connection through; rsync's
	// ssh has to skip the check too, or sync fails on the same unknown host.
	if !sshutil.StrictHostKeyChecking {
		cmd += " -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null"
	}
	configFile := SSHConfigFile
	if configFile == "" {
		if home, err := os.UserHomeDir(); err == nil {
			candidate := filepath.Join(home, ".ssh", "config")
			if _, err := os.Stat(candidate); err == nil {
				configFile = candidate
			}
		}
	}
	if configFile != "" {
		cmd = fmt.Sprintf("%s -F %q", cmd, configFile)
	}
	return cmd
}

// rsyncRemote returns path on the host with the given ssh entry, as rsync
// writes it: [user@]host:path. rsync ends the host at the first colon, so the
// entry's port is left to buildSSHCmd and an IPv6 address goes in brackets.
func rsyncRemote(entry, path string) string {
	target := sshutil.ParseTarget(entry)
	remoteHost := target.Host
	if strings.Contains(remoteHost, ":") {
		remoteHost = "[" + remoteHost + "]"
	}
	if target.User != "" {
		remoteHost = target.User + "@" + remoteHost
	}
	return remoteHost + ":" + path
}

// Sync transfers files from localDir to the remote host using rsync.
// Progress output is streamed to the progress writer if provided.
//
// If conn.InPlace() (local fallback or a local host), sync is skipped entirely.
//
// The rsync command follows the pattern from proof-of-concept.sh:
// - Base flags: -az --delete --force
// - Preserve patterns prevent deletion of specified paths on remote
// - Exclude patterns prevent files from being synced
// - Custom flags from config are appended
func Sync(ctx context.Context, conn *host.Connection, localDir string, cfg config.SyncConfig, progress io.Writer) error {
	return SyncWithOptions(ctx, conn, localDir, cfg, progress, nil)
}

// SyncWithOptions is Sync with optional behavior (e.g. a warning callback
// for provenance mismatches).
//
// Steps, in order: the remote directory check (see ensureRemoteDir), the
// provenance marker, lockfile invalidation (cfg.Invalidations), rsync, then a prune
// pass (see Prune). Notices from each step go through the callbacks on opts;
// see SyncOptions for the nil defaults and for what DryRun skips.
//
// When ctx is done, rsync is interrupted, then killed after rsyncStopGrace, and
// SyncWithOptions returns an ErrInterrupted error. The steps before rsync finish
// first.
//
// It returns an ErrLock error when the run doesn't hold the host's lock any
// more. Nothing was synced then.
func SyncWithOptions(ctx context.Context, conn *host.Connection, localDir string, cfg config.SyncConfig, progress io.Writer, opts *SyncOptions) error {
	// Skip sync for connections that run in the local project dir (local
	// fallback or a local host) - we're already working with local files
	if conn.InPlace() {
		return nil
	}
	if opts == nil {
		opts = &SyncOptions{}
	}
	// The marker has to say where the directory is, whatever directory a later
	// run judges it from.
	localDir, err := filepath.Abs(localDir)
	if err != nil {
		return errors.WrapWithCode(err, errors.ErrSync,
			"Can't tell which directory to sync",
			"Check that the current directory still exists.")
	}

	rsyncPath, err := FindRsync()
	if err != nil {
		return err
	}

	// Ensure remote directory exists before rsync (rsync won't create parent
	// dirs). This also refuses an unsafe directory, so it has to come before
	// anything that deletes.
	if err := ensureRemoteDir(conn); err != nil {
		return err
	}

	if opts.DryRun {
		// Clone so the append never writes into the caller's backing array.
		cfg.Flags = append(slices.Clone(cfg.Flags), "--dry-run")
	}

	// Ensure the SSH control socket directory exists for ControlMaster
	// Non-fatal if it fails: rsync will still work, just without connection reuse
	_ = os.MkdirAll(controlSocketDir, 0700)

	// Warn if the remote dir was last synced from a different tree/machine
	dest := checkSourceMarker(conn, localDir, opts)
	if dest.mixed {
		cfg.Flags = append(slices.Clone(cfg.Flags), "--checksum")
	}

	flags, refused := recordServer(conn, cfg.Flags)
	cfg.Flags = flags

	args, err := BuildArgs(conn, localDir, cfg)
	if err != nil {
		return err
	}

	// The marker's age is what keeps another project's cleanup away from this
	// directory (see Prune), so it has to be fresh before rsync starts. That
	// project may not share our lock. It also names this tree from now on, so it
	// has to say when the other tree's files aren't all replaced yet.
	if !opts.DryRun {
		if err := writeSourceMarker(conn, localDir, cfg.PruneWorktreesEnabled(), dest); err != nil {
			return err
		}
	}

	// Delete remote install dirs made stale by a changed lockfile, so rsync's
	// preserve rules don't keep them around. A sync that couldn't be recorded has
	// failed by now, without deleting anything.
	if err := invalidateStaleDirectories(conn, localDir, cfg.Invalidations, opts.Invalidated, opts.DryRun); err != nil {
		return err
	}

	stderr, err := runRsync(ctx, rsyncPath, args, progress)
	if refusal := refused(stderr); refusal != nil {
		return refusal
	}
	if err != nil {
		if ctx.Err() != nil {
			return syncInterruptedError(ctx.Err(), conn.Name)
		}
		return handleRsyncError(err, conn.Name, stderr)
	}

	if opts.DryRun {
		return nil
	}

	// Again, now that every file is this tree's. The synced files could also have
	// had a marker of their own.
	dest.mixed = false
	if err := writeSourceMarker(conn, localDir, cfg.PruneWorktreesEnabled(), dest); err != nil {
		return err
	}

	if opts.GuardRemoval != nil && ctx.Err() == nil && cfg.PruneWorktreesEnabled() {
		return pruneAfterSync(conn, localDir, opts)
	}

	return nil
}

// syncInterruptedError reports a sync to a host stopped by its context, whose
// error is cause.
func syncInterruptedError(cause error, hostName string) error {
	return errors.WrapWithCode(cause, errors.ErrInterrupted,
		fmt.Sprintf("The sync to '%s' was interrupted", hostName),
		"The files there may be a mix of old and new. Run the command again to finish the sync.")
}

// pruneAfterSync removes the directories on the host that nothing needs any
// more. A failure is a prune_failed warning: it never fails the sync that just
// succeeded. The only errors are ErrLock, when this run lost the host, and
// host.Within's, when the host stopped answering: the connection is closed then,
// so nothing that comes after the sync could run.
func pruneAfterSync(conn *host.Connection, localDir string, opts *SyncOptions) error {
	_, err := Prune(conn, localDir, PruneOptions{IdleAfter: opts.PruneIdleAfter, GuardRemoval: opts.GuardRemoval, Pruned: opts.Pruned})
	if lostHost(err) {
		return err
	}
	if err == nil || opts.Warn == nil {
		return nil
	}
	opts.Warn(SyncWarning{
		Code:    "prune_failed",
		Message: fmt.Sprintf("couldn't clean up old synced directories on %s: %v", conn.Name, err),
		Details: map[string]interface{}{"code": "prune_failed", "error": err.Error()},
	})
	return nil
}

// recordServer has the host put the rsync it's about to run for this run on
// record with the run's other commands (see sshutil.JobRecorder), so that a run
// that takes the host over can wait for it or stop it. It returns flags, the
// user's own, changed to do that, and what to call with rsync's stderr once it's
// over: that returns an error when the host kept rsync from starting, because
// this run lost it or the host couldn't record it.
func recordServer(conn *host.Connection, flags []string) (recorded []string, refused func(stderr string) error) {
	recorder, ok := conn.Client.(sshutil.JobRecorder)
	if !ok {
		return flags, neverRefused
	}
	program, others := cutRsyncPath(flags)
	command, refused := recorder.RecordedProgram(program)
	if command == program {
		return flags, refused
	}
	return append(others, "--rsync-path="+command), refused
}

// cutRsyncPath takes the --rsync-path flags out of flags, and returns the
// program that the last of them, the one that counts, has the host run for
// rsync. rsync lets that be any shell command, such as "cd /src && rsync", and
// adds its arguments at the end.
func cutRsyncPath(flags []string) (program string, others []string) {
	const flag = "--rsync-path"
	program = "rsync"
	for i := 0; i < len(flags); i++ {
		value, found := strings.CutPrefix(flags[i], flag+"=")
		if flags[i] == flag && i+1 < len(flags) {
			i++
			value, found = flags[i], true
		}
		if !found {
			others = append(others, flags[i])
			continue
		}
		program = fmt.Sprintf(`sh -c 'command=$1; shift; eval "$command \"\$@\""' rr-rsync %s`, util.ShellQuote(value))
	}
	return program, others
}

// execRecorded runs program, shell words that name a program and its arguments,
// on the host like Client.Exec does. It's for what changes the project's
// directory: like rsync, it's on record while it runs. Instead of running it
// returns an ErrLock error when this run lost the host, and an ErrLockFailed one
// when the host can't record it. ask is how long the host
// gets: untilLimit or conn.AskWhileAlive.
func execRecorded(conn *host.Connection, ask func(cmd string) (host.Answer, error), program string) (stdout, stderr []byte, exitCode int, err error) {
	refused := neverRefused
	if recorder, ok := conn.Client.(sshutil.JobRecorder); ok {
		program, refused = recorder.RecordedProgram(program)
	}
	answer, err := ask(program)
	if refusal := refused(string(answer.Stderr)); refusal != nil {
		return nil, nil, -1, refusal
	}
	return answer.Stdout, answer.Stderr, answer.ExitCode, err
}

// untilLimit is execRecorded's ask for a short command.
func untilLimit(conn *host.Connection) func(cmd string) (host.Answer, error) {
	return func(cmd string) (host.Answer, error) {
		return conn.Ask(context.Background(), answerLimit, cmd)
	}
}

// lostHost reports whether err means nothing more can run on the host: this run
// lost its lock, or the host doesn't answer.
func lostHost(err error) bool {
	return errors.IsCode(err, errors.ErrLock) || stderrors.Is(err, sshutil.ErrNoAnswer)
}

// neverRefused is recordServer's refused for an rsync that isn't on record.
func neverRefused(string) error { return nil }

// BuildArgs constructs the rsync command arguments.
// Exported for testing command construction without running rsync.
func BuildArgs(conn *host.Connection, localDir string, cfg config.SyncConfig) ([]string, error) {
	if conn == nil {
		return nil, errors.New(errors.ErrSync,
			"No connection provided",
			"Connect to the remote host first.")
	}

	// Ensure localDir ends with / so rsync syncs contents, not directory itself
	localDir = filepath.Clean(localDir)
	if !strings.HasSuffix(localDir, "/") {
		localDir += "/"
	}

	// Build remote destination: [user@]host:remote-dir
	remoteDir := config.ExpandRemote(conn.Host.Dir)
	if !strings.HasSuffix(remoteDir, "/") {
		remoteDir += "/"
	}
	remoteDest := rsyncRemote(conn.Alias, remoteDir)

	// Base flags following proof-of-concept.sh pattern
	args := []string{
		"-az",      // archive mode, compress
		"--delete", // delete files on remote not in source
		"--force",  // force deletion of non-empty dirs
	}

	// Use SSH with ControlMaster for connection reuse and user's SSH config
	// for ProxyCommand, IdentityFile, and other host-specific settings.
	args = append(args, "-e", buildSSHCmd(conn.Alias))

	// Add progress info flag for parsing
	args = append(args, "--info=progress2")

	// Protect the provenance marker rr writes after each sync - it never
	// exists locally, so --delete would remove it without this rule
	args = append(args, fmt.Sprintf("--filter=P /%s", sourceMarkerFile))

	// The clone ID belongs to this clone alone. A sync.exclude without .git
	// would copy it to the remote.
	args = append(args, "--exclude="+cloneIDFile)

	// Add preserve patterns as filters (P = protect from deletion)
	// These go BEFORE excludes so they protect paths that might otherwise be deleted
	for _, pattern := range cfg.Preserve {
		// Handle both simple patterns and patterns with subdirs
		args = append(args, fmt.Sprintf("--filter=P %s", pattern))
		// Also protect the pattern in any subdirectory
		if !strings.HasPrefix(pattern, "**/") {
			args = append(args, fmt.Sprintf("--filter=P **/%s", pattern))
		}
	}

	// Add exclude patterns
	for _, pattern := range cfg.Exclude {
		args = append(args, fmt.Sprintf("--exclude=%s", pattern))
	}

	// Respect .gitignore patterns as additional excludes. Placed after explicit
	// preserves and excludes so .rr.yaml rules take precedence (rsync is first-match-wins).
	if cfg.RespectGitignore {
		gitignoreArgs, err := gitignoreFilterArgs(localDir)
		if err != nil {
			return nil, err
		}
		args = append(args, gitignoreArgs...)
	}

	// Add custom flags from config
	args = append(args, cfg.Flags...)

	// Source and destination last
	args = append(args, localDir, remoteDest)

	return args, nil
}

// gitignoreFilterArgs reads the top-level .gitignore in localDir and
// translates it into rsync --filter rules.
//
// This exists because rsync's own .gitignore support (--filter=':- .gitignore')
// has no concept of git's "!pattern" negation. Rsync's merge-file format
// only understands a bare "!" as "clear every rule read so far" - it is not
// per-pattern and does not mean "re-include this path". So a .gitignore
// containing an unanchored "data/" exclude followed by
// "!frontend/tests/mocks/data/" to carve out an exception (a completely
// normal, common pattern) would silently drop that path from every sync,
// with git itself reporting the path as NOT ignored the whole time -
// making the discrepancy very hard to spot.
//
// Git resolves a .gitignore with "last matching pattern wins" (top to
// bottom). Rsync's filter list is "first matching rule wins". To reproduce
// git's semantics we emit rules in REVERSED file order, with each
// "!pattern" line becoming an rsync include ("+") and every other line
// becoming an exclude ("-").
//
// There's one more wrinkle, straight from `git help gitignore`: "It is not
// possible to re-include a file if a parent directory of that file is
// excluded." Whether a negation is actually reachable depends on
// resolving EVERY ancestor directory independently, root to leaf, and
// stopping the moment one resolves as excluded - deeper patterns never
// get a say once that happens. Concretely (all verified against real
// git):
//
//   - A bare directory-unit exclude ("build/") always kills a negation of
//     anything underneath, in EITHER file order, unless "build/" is
//     itself separately re-included by its own "!build/" line.
//   - A wildcard exclude of a directory's children ("build/*") does NOT
//     poison the directory itself, so "!build/keep-me/" can still live -
//     provided it comes after "build/*" in the file (ordinary
//     last-match-wins).
//   - This nests: "a/" excluded then "!a/" re-included then "a/b/"
//     excluded then "!a/b/" re-included means a/b/anything is NOT
//     ignored, because each ancestor resolves independently once its own
//     parent is clear.
//
// We approximate full git resolution with a bounded check scoped to what
// this function actually needs (only NEGATED lines can possibly need
// rescuing from an rsync exclude): for a "!pattern" line, walk pattern's
// ancestors root to leaf. An ancestor is "poisoned" if the LAST bare
// directory-unit pattern for that exact ancestor, anywhere earlier in the
// file, is an exclude with no later re-include for that same ancestor.
// The negation is dead the moment any ancestor is poisoned. This covers
// arbitrarily deep nesting without a full gitignore glob matcher, at the
// cost of only comparing bare directory-unit patterns exactly (not
// wildcards) - sufficient because a wildcard exclude can never poison an
// ancestor per the rule above.
//
// Git also ties a pattern with a slash before its end to the .gitignore's
// directory, while rsync matches it at any depth. parseGitignoreRule roots
// those patterns before any of the logic here compares or emits them.
//
// Live negations still need their ancestor directories explicitly
// included, or rsync will never descend far enough to see the file - an
// exclude on an ancestor directory prevents rsync from looking inside it
// at all, independent of the poisoned-ancestor check above.
//
// Scope: only the repo-root .gitignore is read, matching what rsync's
// previous ':- .gitignore' invocation covered. Nested per-directory
// .gitignore files are not merged; if that's needed later, extend this to
// walk the tree the way git itself does.
func gitignoreFilterArgs(localDir string) ([]string, error) {
	path := filepath.Join(localDir, ".gitignore")
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, errors.WrapWithCode(err, errors.ErrSync,
			"Couldn't read .gitignore",
			"Check the file's permissions or disable respect_gitignore in .rr.yaml.")
	}
	defer f.Close()

	var rules []gitignoreRule
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		rules = append(rules, parseGitignoreRule(trimmed))
	}
	if err := scanner.Err(); err != nil {
		return nil, errors.WrapWithCode(err, errors.ErrSync,
			"Couldn't read .gitignore",
			"Check the file's permissions or disable respect_gitignore in .rr.yaml.")
	}

	var args []string
	seenIncludes := make(map[string]bool)

	// Reversed file order: git's last-matching-pattern-wins becomes
	// rsync's first-matching-rule-wins.
	for i := len(rules) - 1; i >= 0; i-- {
		pattern := rules[i].pattern

		if rules[i].negated {
			if anyAncestorPoisoned(pattern, rules) {
				// Dead negation: an ancestor directory resolves excluded
				// per git's own rules. Git can never resurrect this path
				// either, so emit nothing.
				continue
			}
			for _, parent := range ancestorDirs(pattern) {
				if seenIncludes[parent] {
					continue
				}
				seenIncludes[parent] = true
				args = append(args, fmt.Sprintf("--filter=+ %s", parent))
			}
			if !seenIncludes[pattern] {
				seenIncludes[pattern] = true
				args = append(args, fmt.Sprintf("--filter=+ %s", pattern))
			}
		} else {
			args = append(args, fmt.Sprintf("--filter=- %s", pattern))
		}
	}

	return args, nil
}

// gitignoreRule is one .gitignore line, with its pattern written the way
// rsync needs it to match the same paths.
type gitignoreRule struct {
	pattern string
	negated bool
}

// parseGitignoreRule splits the "!" off a .gitignore line and normalizes the
// pattern, so excludes, negations and ancestor checks all compare the same form.
func parseGitignoreRule(line string) gitignoreRule {
	pattern, negated := strings.CutPrefix(line, "!")
	return gitignoreRule{
		pattern: anchorGitignorePattern(unescapeGitignorePattern(pattern)),
		negated: negated,
	}
}

// anchorGitignorePattern adds a leading "/" to a pattern that git ties to the
// .gitignore's directory: one with a slash anywhere but the end. "docs/build/"
// becomes "/docs/build/", while "build/" and "**/docs/build/" still match at
// any depth.
func anchorGitignorePattern(pattern string) string {
	if strings.HasPrefix(pattern, "/") || strings.HasPrefix(pattern, "**/") {
		return pattern
	}
	if !strings.Contains(strings.TrimSuffix(pattern, "/"), "/") {
		return pattern
	}
	return "/" + pattern
}

// unescapeGitignorePattern strips gitignore's backslash-escape from a
// literal leading "!" or "#" so rsync sees the intended literal character.
func unescapeGitignorePattern(pattern string) string {
	if strings.HasPrefix(pattern, "\\!") || strings.HasPrefix(pattern, "\\#") {
		return pattern[1:]
	}
	return pattern
}

// anyAncestorPoisoned reports whether any ancestor directory of pattern
// resolves to excluded, per git's rule that a directory-unit exclude with
// no later re-include for that exact directory poisons everything
// beneath it regardless of deeper negations. Ancestors are checked root
// to leaf so a poisoned parent short-circuits before a clear grandparent
// could otherwise be mistaken for permission to descend.
func anyAncestorPoisoned(pattern string, rules []gitignoreRule) bool {
	for _, ancestor := range ancestorDirs(pattern) {
		if dirResolvesExcluded(ancestor, rules) {
			return true
		}
	}
	return false
}

// dirResolvesExcluded reports whether dirPattern (a directory-unit
// pattern like "/build/" or "/frontend/tests/mocks/") is excluded per the
// LAST bare directory-unit rule anywhere in the file that names that
// directory. Only bare directory patterns count, never wildcards, since
// a wildcard exclude of a directory's children (e.g. "build/*") can
// never poison the directory itself.
//
// Per gitignore's own matching rules, a pattern with no slash (besides a
// possible trailing one) is UNANCHORED and matches at any depth by its
// final path segment alone - e.g. "mocks/" matches
// "/frontend/tests/mocks/" the same way it matches a top-level "/mocks/".
// A pattern containing an interior slash is anchored to that exact path.
// This mirrors real git: verified with git check-ignore that a bare
// "mocks/" rule poisons a "!frontend/tests/mocks/data/" negation even
// though the exclude pattern is never anchored to the full ancestor path.
func dirResolvesExcluded(dirPattern string, rules []gitignoreRule) bool {
	excluded := false
	for _, rule := range rules {
		if !dirPatternMatches(rule.pattern, dirPattern) {
			continue
		}
		excluded = !rule.negated
	}
	return excluded
}

// dirPatternMatches reports whether gitignore directory pattern matches
// ancestor (both normalized as "/a/b/" style paths). An exact match always
// counts. An unanchored pattern (no interior slash) additionally matches
// by ancestor's final path segment, per gitignore's own rule that such a
// pattern applies at any depth.
func dirPatternMatches(pattern, ancestor string) bool {
	if pattern == ancestor {
		return true
	}
	interior := strings.TrimSuffix(pattern, "/")
	if strings.Contains(interior, "/") {
		return false // anchored to a specific path, already checked above
	}
	trimmedAncestor := strings.TrimSuffix(ancestor, "/")
	segments := strings.Split(trimmedAncestor, "/")
	return segments[len(segments)-1]+"/" == pattern
}

// ancestorDirs returns rsync directory-match patterns (each ending in "/")
// for every parent directory of pattern, from shallowest to deepest. E.g.
// "/frontend/tests/mocks/data/" yields ["/frontend/", "/frontend/tests/",
// "/frontend/tests/mocks/"].
func ancestorDirs(pattern string) []string {
	// Anchoring ("/" prefix) doesn't change parent segmentation, only where
	// rsync starts matching from - strip it for splitting, the "/" prefix
	// on each emitted parent below re-adds equivalent anchoring behavior
	// via rsync's leading-slash rule.
	anchored := strings.HasPrefix(pattern, "/")
	trimmed := strings.TrimPrefix(pattern, "/")
	trimmed = strings.TrimSuffix(trimmed, "/")

	segments := strings.Split(trimmed, "/")
	if len(segments) <= 1 {
		return nil
	}

	var parents []string
	var prefix string
	for _, seg := range segments[:len(segments)-1] {
		prefix += seg + "/"
		if anchored {
			parents = append(parents, "/"+prefix)
		} else {
			parents = append(parents, prefix)
		}
	}
	return parents
}

// streamOutput reads from r and writes each line to w.
// It handles both \n and \r as line delimiters since rsync uses \r for progress updates.
// If the scan stops early (a read error), the rest of r is drained so rsync
// never blocks on a full pipe while holding the lock.
func streamOutput(r io.Reader, w io.Writer) {
	scanner := bufio.NewScanner(r)
	scanner.Split(scanLinesWithCR)
	for scanner.Scan() {
		line := scanner.Text()
		if line != "" {
			fmt.Fprintln(w, line)
		}
	}
	_, _ = io.Copy(io.Discard, r)
}

// maxLineChunk is the most bytes scanLinesWithCR buffers while waiting for a
// delimiter. It sits well below bufio.MaxScanTokenSize (64 KB), where the
// scanner gives up with ErrTooLong and stops reading.
const maxLineChunk = 32 * 1024

// scanLinesWithCR is a split function that handles both \n and \r as line delimiters.
// This is necessary because rsync's --info=progress2 uses \r to update progress in-place.
// A line longer than maxLineChunk is returned in maxLineChunk-sized pieces, so
// no output is lost and the scanner never hits its token limit.
func scanLinesWithCR(data []byte, atEOF bool) (advance int, token []byte, err error) {
	if atEOF && len(data) == 0 {
		return 0, nil, nil
	}
	// Look for \r or \n
	for i, b := range data {
		if b == '\n' || b == '\r' {
			// Skip empty tokens from consecutive delimiters (e.g., \r\n)
			return i + 1, data[0:i], nil
		}
	}
	if len(data) >= maxLineChunk {
		return maxLineChunk, data[:maxLineChunk], nil
	}
	// At EOF, return remaining data
	if atEOF {
		return len(data), data, nil
	}
	// Request more data
	return 0, nil, nil
}

// isRsyncVersionError checks if the error output indicates an rsync version incompatibility.
// The --info=progress2 flag requires rsync 3.1.0 or later.
func isRsyncVersionError(output string) bool {
	return strings.Contains(output, "unrecognized option") &&
		strings.Contains(output, "--info=progress2")
}

// rsyncVersionSuggestion returns platform-specific upgrade instructions.
func rsyncVersionSuggestion() string {
	return "The --info=progress2 flag requires rsync 3.1.0+.\n" +
		"  macOS: brew install rsync (then ensure /opt/homebrew/bin is in PATH)\n" +
		"  Linux: apt install rsync or yum install rsync\n" +
		"  Run 'rr doctor' to check your rsync version."
}

// handleRsyncError wraps rsync exit errors with helpful messages.
func handleRsyncError(err error, hostName string, stderrOutput string) error {
	exitErr, ok := err.(*exec.ExitError)
	if !ok {
		return errors.WrapWithCode(err, errors.ErrSync,
			"rsync failed",
			"Try running rsync manually to diagnose")
	}

	// rsync exit codes have specific meanings
	// See: https://download.samba.org/pub/rsync/rsync.1
	exitCode := exitErr.ExitCode()

	// Check for rsync version incompatibility first (before generic exit code handling)
	if isRsyncVersionError(stderrOutput) {
		return errors.New(errors.ErrSync,
			"rsync version too old",
			rsyncVersionSuggestion())
	}

	msg, suggestion, _ := rsyncExitDescription(exitCode, hostName)
	return errors.WrapWithCode(err, errors.ErrSync, msg, suggestion)
}

// rsyncExitDescription maps an rsync exit code to a message and a suggestion.
// known is false for a code with no entry of its own, which gets a generic message.
func rsyncExitDescription(exitCode int, hostName string) (msg, suggestion string, known bool) {
	known = true
	switch exitCode {
	case 1:
		msg = "rsync syntax or usage error"
		suggestion = "Check your rsync configuration for invalid options"
	case 2:
		msg = "rsync protocol incompatibility"
		suggestion = "Ensure rsync versions are compatible on local and remote"
	case 3:
		msg = "File selection error"
		suggestion = "Check that source paths exist and are readable"
	case 5:
		msg = "Error starting client-server protocol"
		suggestion = "Check SSH connection and remote rsync installation"
	case 10:
		msg = "Error in socket I/O"
		suggestion = "Check network connectivity to the remote host"
	case 11:
		msg = "Error in file I/O"
		suggestion = "Check disk space and file permissions on both local and remote"
	case 12:
		msg = "Error in rsync protocol data stream"
		suggestion = "This may indicate a corrupted transfer, try again"
	case 23:
		msg = "Partial transfer due to error"
		suggestion = "Some files may have permission issues, check the output above"
	case 24:
		msg = "Partial transfer due to vanished source files"
		suggestion = "Files were modified during sync, this is usually harmless"
	case 255:
		msg = fmt.Sprintf("SSH connection to '%s' failed", hostName)
		suggestion = "Check that the host is reachable: ssh " + hostName
	default:
		known = false
		msg = fmt.Sprintf("rsync exited with code %d", exitCode)
		suggestion = "Check the output above for specific error details"
	}

	return msg, suggestion, known
}

// InvalidationNotifyFunc is called when a stale directory is about to be
// removed (or, in a dry run, would be). dir is the relative path (e.g.
// "node_modules/"), lockfile is the triggering lockfile. When nil, nothing is
// reported: this package never prints, so callers that want the notice pass
// a callback.
type InvalidationNotifyFunc func(dir, lockfile string)

// invalidateStaleDirectories checks each lockfile invalidation entry and
// deletes the corresponding remote directories when the local lockfile is
// newer than the remote directory. This handles the common case where a
// lockfile (bun.lock, package-lock.json, etc.) is updated locally but the
// remote install directory (node_modules/, .venv/, etc.) is stale and won't
// be re-installed because rsync preserves it.
//
// Skip silently if conn is nil, local, or invalidations is empty. A remote
// directory that doesn't exist is skipped too: there's nothing to delete, and
// it makes a repeat call right after a successful one a silent no-op. A
// remote directory whose age can't be read is an error: deleting it could
// throw away a fresh install, and skipping it could leave a stale one. With
// dryRun, each stale directory is reported but nothing is deleted.
//
// SyncWithOptions calls this before rsync.
func invalidateStaleDirectories(conn *host.Connection, localDir string, invalidations []config.LockfileInvalidation, notify InvalidationNotifyFunc, dryRun bool) error {
	if conn == nil || conn.InPlace() || conn.Client == nil || len(invalidations) == 0 {
		return nil
	}

	remoteDir := config.ExpandRemote(conn.Host.Dir)

	for _, inv := range invalidations {
		if inv.Lockfile == "" || len(inv.Dirs) == 0 {
			continue
		}

		// Check if lockfile exists locally
		localLockfile := filepath.Join(localDir, inv.Lockfile)
		localInfo, err := os.Stat(localLockfile)
		if err != nil {
			// Lockfile doesn't exist locally - nothing to invalidate
			continue
		}
		localMtime := localInfo.ModTime().Unix()

		// For each directory this lockfile controls, check the remote mtime
		for _, dir := range inv.Dirs {
			remotePath := remoteDir + "/" + config.InvalidationPath(dir)

			remoteMtime, exists, err := remoteDirMtime(conn, remotePath, dir, inv.Lockfile)
			if err != nil {
				return err
			}
			if !exists {
				continue // nothing on the remote to invalidate
			}

			// If local lockfile is newer than remote dir, delete the remote
			// directory so the package manager reinstalls
			if localMtime > remoteMtime {
				if notify != nil {
					notify(dir, inv.Lockfile)
				}
				if dryRun {
					continue
				}

				rmCmd := fmt.Sprintf("rm -rf %s", util.ShellQuotePreserveTilde(remotePath))
				_, rmStderr, rmExit, rmErr := execRecorded(conn, conn.AskWhileAlive, rmCmd)
				if lostHost(rmErr) {
					return rmErr
				}
				if rmErr != nil {
					return errors.WrapWithCode(rmErr, errors.ErrSync,
						fmt.Sprintf("Failed to delete stale remote directory %s", dir),
						"Check SSH connection and remote permissions.")
				}
				if rmExit != 0 {
					return errors.New(errors.ErrSync,
						fmt.Sprintf("Failed to delete stale remote directory %s", dir),
						fmt.Sprintf("Remote error: %s", strings.TrimSpace(string(rmStderr))))
				}
			}
		}
	}

	return nil
}

// remoteDirAbsent is what the invalidation stat command prints when the
// remote directory doesn't exist.
const remoteDirAbsent = "absent"

// remoteDirMtime returns the modification time (Unix seconds) of the remote
// directory at remotePath, or exists=false when it isn't there. dir and
// lockfile only name the invalidation entry in errors. Any failure to read
// the age (the command failing to run, both stat variants failing, or
// output that isn't a number) is an error, never a guess.
func remoteDirMtime(conn *host.Connection, remotePath, dir, lockfile string) (mtime int64, exists bool, err error) {
	// GNU stat first, then BSD/macOS stat. If both fail, the second one's
	// error and exit status come back.
	statCmd := fmt.Sprintf(
		`d=%s; if [ -e "$d" ]; then stat -c "%%Y" "$d" 2>/dev/null || stat -f "%%m" "$d"; else echo %s; fi`,
		util.ShellQuotePreserveTilde(remotePath), remoteDirAbsent,
	)
	msg := fmt.Sprintf("Couldn't read the age of remote %s to check it against %s", dir, lockfile)
	suggestion := fmt.Sprintf("Check that %s on the remote is readable, or delete it there so the next install starts fresh.", remotePath)

	answer, execErr := conn.Ask(context.Background(), answerLimit, statCmd)
	if stderrors.Is(execErr, sshutil.ErrNoAnswer) {
		return 0, false, execErr
	}
	if execErr != nil {
		return 0, false, errors.WrapWithCode(execErr, errors.ErrSync, msg,
			"Check the SSH connection to the host and try again.")
	}
	if answer.ExitCode != 0 {
		detail := strings.TrimSpace(string(answer.Stderr))
		if detail == "" {
			detail = fmt.Sprintf("stat exited with code %d", answer.ExitCode)
		}
		return 0, false, errors.New(errors.ErrSync, msg,
			fmt.Sprintf("Remote error: %s. %s", detail, suggestion))
	}

	out := strings.TrimSpace(string(answer.Stdout))
	if out == remoteDirAbsent {
		return 0, false, nil
	}
	mtime, parseErr := strconv.ParseInt(out, 10, 64)
	if parseErr != nil {
		return 0, false, errors.New(errors.ErrSync, msg,
			fmt.Sprintf("stat printed %q instead of a timestamp. %s", out, suggestion))
	}
	return mtime, true, nil
}

// unsafeRemoteDirExit is the exit code checkRemoteDirScript uses to refuse a
// directory. mkdir and the shells don't use it.
const unsafeRemoteDirExit = 93

// createRemoteDirScript creates the directory $1. For a directory that is
// already there it does nothing, so checking afterwards still leaves a refused
// directory as it was, and the check sees where a path such as "~/new/.." leads
// once "new" exists.
const createRemoteDirScript = `mkdir -p -- "$1" || exit; `

// checkRemoteDirScript refuses the directory $1 if it is the filesystem root,
// the login user's home directory or a parent of it. $2 is that home as the
// login shell spells it, which is set even when $HOME isn't. A directory that
// doesn't exist passes.
//
// It compares with -ef (same file on disk), because one directory can have
// several spellings: symlinks, doubled slashes, another case on macOS. The
// parents of home are walked twice, as spelled and with symlinks resolved,
// because the two can go through different directories.
//
// The script has to stay on one line without a "!": in csh, neither a newline
// nor history expansion is literal inside single quotes.
var checkRemoteDirScript = fmt.Sprintf(`[ "$1" -ef / ] && exit %[1]d; `+
	`for home in "$2" "$(cd 2>/dev/null && pwd -P)"; do `+
	`until [ "${home#/}" = "$home" ]; do `+
	`[ "$1" -ef "$home" ] && exit %[1]d; `+
	`home=${home%%/*}; `+
	`done; done; exit 0`, unsafeRemoteDirExit)

// validateRemoteDir refuses the directories that rr and rsync read differently,
// so a check on the host would look at one path and rsync would write to
// another. The remote shell drops a newline from the path rsync sends, and
// expands "~name" and wildcards, which rr's own commands quote. Before 3.2.4
// rsync leaves variables and command substitutions to that shell too.
func validateRemoteDir(hostName, remoteDir string) error {
	if strings.ContainsFunc(remoteDir, unicode.IsControl) {
		return errors.New(errors.ErrConfig,
			fmt.Sprintf("Host '%s' has a line break or another control character in its 'dir': %q", hostName, remoteDir),
			"Write 'dir' on one line in ~/.rr/config.yaml, without '|' or '>'.")
	}
	if strings.TrimSpace(remoteDir) != remoteDir {
		return errors.New(errors.ErrConfig,
			fmt.Sprintf("Host '%s' has a space at the start or end of its 'dir': '%s'", hostName, remoteDir),
			"Remove the space in ~/.rr/config.yaml.")
	}
	if strings.HasPrefix(remoteDir, "~") && remoteDir != "~" && !strings.HasPrefix(remoteDir, "~/") {
		return errors.New(errors.ErrConfig,
			fmt.Sprintf("Host '%s' has a 'dir' rr can't use: '%s' starts with '~' and a name", hostName, remoteDir),
			"Use ~/ for the login user's home directory, or an absolute path.")
	}
	if strings.ContainsAny(remoteDir, "*?$`") {
		return errors.New(errors.ErrConfig,
			fmt.Sprintf("Host '%s' has a 'dir' rr can't use: '%s' has a wildcard, variable or command in it", hostName, remoteDir),
			"Write the path out. rr expands only ~/, ${HOME}, ${USER} and ${PROJECT}.")
	}
	return nil
}

// runRemoteDirScript runs script on the host with remoteDir as $1 and returns
// an ErrConfig error if it refuses the directory. action names what the script
// does, for the error when it fails.
//
// The login shell expands the leading tilde, as it does for the path rsync
// sends. The script itself runs in sh, so the login shell's dialect and
// aliases don't matter.
func runRemoteDirScript(conn *host.Connection, remoteDir, action, script string) error {
	if err := validateRemoteDir(conn.Name, remoteDir); err != nil {
		return err
	}

	cmd := fmt.Sprintf("sh -c %s sh %s ~", util.ShellQuote(script), util.ShellQuotePreserveTilde(remoteDir))
	answer, err := conn.Ask(context.Background(), answerLimit, cmd)
	if stderrors.Is(err, sshutil.ErrNoAnswer) {
		return err
	}
	if err != nil {
		return errors.WrapWithCode(err, errors.ErrSync,
			fmt.Sprintf("Couldn't %s remote directory", action),
			"Check your SSH connection.")
	}
	if answer.ExitCode == unsafeRemoteDirExit {
		return errors.New(errors.ErrConfig,
			fmt.Sprintf("Host '%s' has an unsafe 'dir': '%s' is the login user's home directory, or a directory that contains it", conn.Name, remoteDir),
			"Sync deletes everything in it that isn't in the project. Set 'dir' to a directory just for the project, like ~/rr/${PROJECT}.")
	}
	if answer.ExitCode != 0 {
		return errors.New(errors.ErrSync,
			fmt.Sprintf("Couldn't %s remote directory %s", action, remoteDir),
			fmt.Sprintf("Remote error: %s", strings.TrimSpace(string(answer.Stderr))))
	}
	return nil
}

// CheckRemoteDir returns an error unless it's safe to delete remoteDir, a
// host's expanded dir: ErrConfig when it is the filesystem root, the login
// user's home directory or a parent of it, ErrSync when the host couldn't
// run the check, host.Within's error when it doesn't answer. A directory that
// doesn't exist is safe.
func CheckRemoteDir(conn *host.Connection, remoteDir string) error {
	return runRemoteDirScript(conn, remoteDir, "check", checkRemoteDirScript)
}

// ensureRemoteDir creates the remote sync directory if it doesn't exist.
// rsync requires the target directory (or at least its parent) to exist.
//
// It returns an ErrConfig error for the directories CheckRemoteDir refuses:
// rsync runs with --delete, so syncing there would wipe the user's files. Only
// the host can tell what the path resolves to, which is why config validation
// doesn't check it.
func ensureRemoteDir(conn *host.Connection) error {
	if conn == nil || conn.Client == nil {
		return errors.New(errors.ErrSync,
			"No SSH connection available",
			"Connect to the remote host first.")
	}
	remoteDir := config.ExpandRemote(conn.Host.Dir)
	if err := validateRemoteDir(conn.Name, remoteDir); err != nil {
		return err
	}

	// Some rsync builds before 3.2.4 don't escape these, so the remote shell
	// cuts the path rsync sends there and rsync writes to the first part.
	if end := strings.IndexAny(remoteDir, " ;&|<>()"); end > 0 {
		err := CheckRemoteDir(conn, remoteDir[:end])
		if errors.IsCode(err, errors.ErrConfig) {
			return errors.New(errors.ErrConfig,
				fmt.Sprintf("Host '%s' has an unsafe 'dir': some rsync versions cut '%s' off after '%s', which is the login user's home directory or contains it", conn.Name, remoteDir, remoteDir[:end]),
				"Sync deletes everything in it that isn't in the project. Set 'dir' to a path without spaces or shell characters, like ~/rr/${PROJECT}.")
		}
		if err != nil {
			return err
		}
	}
	return runRemoteDirScript(conn, remoteDir,
		"create", createRemoteDirScript+checkRemoteDirScript)
}
