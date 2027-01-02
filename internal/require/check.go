package require

import (
	"context"
	stderrors "errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/exec"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/util"
	"github.com/rileyhilliard/rr/pkg/sshutil"
)

// notFoundMarker is what the lookup prints when the tool isn't there, so a
// missing tool (exit 0, marker) is told apart from a check that couldn't run
// (a failed setup command or host shell: non-zero exit).
const notFoundMarker = "rr-require: not found"

// checkLimit is how long one lookup may take. It runs the user's rc files and
// setup_commands first, which can need longer than rr's own commands. A var so
// tests can shorten it.
var checkLimit = time.Minute

// CheckRequirement verifies a single tool exists on the remote host.
// Uses "command -v <tool>" which is POSIX-compliant and works across shells.
//
// The lookup runs the way rr runs commands there (rc files, the host's
// setup_commands, its shell), so a tool those put on PATH counts as present.
// The cd into the project dir is soft: the dir doesn't exist before the first
// sync.
//
// The error is non-nil when the lookup couldn't run (the host's shell or
// setup_commands failed), which would otherwise read as every tool missing. A
// host that doesn't answer within checkLimit is given up (see host.Within).
func CheckRequirement(ctx context.Context, conn *host.Connection, tool string) (CheckResult, error) {
	result := CheckResult{
		Name:       tool,
		CanInstall: exec.CanInstallTool(tool),
	}

	// Validate tool name to prevent command injection
	if !ValidateToolName(tool) {
		result.Satisfied = false
		return result, nil
	}

	// Use "command -v" for POSIX-compliant tool detection
	cmd := fmt.Sprintf("command -v %s || echo %s", tool, util.ShellQuote(notFoundMarker))
	env := conn.Host
	env.Dir = ""
	if conn.Host.Dir != "" {
		// Relative PATH entries (./node_modules/.bin) resolve from the
		// project dir, as in a run, once a sync has created it.
		dir := util.ShellQuotePreserveTilde(config.ExpandRemote(conn.Host.Dir))
		cmd = fmt.Sprintf("{ cd %s 2>/dev/null || true; } && %s", dir, cmd)
	}
	answer, err := conn.Ask(ctx, checkLimit, exec.BuildRemoteCommand(cmd, &env))

	if err != nil {
		if stderrors.Is(err, sshutil.ErrNoAnswer) {
			return result, err // it names the host and says what to do
		}
		if sshutil.IsConnectionLost(err) {
			return result, errors.WrapWithCode(err, errors.ErrSSH,
				fmt.Sprintf("Lost the connection while checking for %s", tool),
				"Run it again.")
		}
		// The client's code says whether it's the connection or, on a local
		// host, starting the command.
		code := errors.ErrExec
		var clientErr *errors.Error
		if stderrors.As(err, &clientErr) {
			code = clientErr.Code
		}
		return result, errors.WrapWithCode(err, code,
			fmt.Sprintf("Couldn't check for %s on the host", tool),
			"Try again, or check on the host yourself: command -v "+tool)
	}
	if answer.ExitCode != 0 {
		detail := strings.TrimSpace(string(answer.Stderr))
		if detail == "" {
			detail = fmt.Sprintf("exit code %d", answer.ExitCode)
		}
		return result, errors.New(errors.ErrExec,
			fmt.Sprintf("Couldn't check requirements on the host: %s", detail),
			"Check the host's shell and setup_commands in ~/.rr/config.yaml, or run them on the host to see what fails.")
	}

	// rc files and setup_commands can print before the lookup runs (e.g. "nvm
	// use" announcing a version); command -v's answer is the last line.
	out := strings.TrimSpace(string(answer.Stdout))
	found := out[strings.LastIndex(out, "\n")+1:]
	// An alias from an rc file isn't expanded when rr runs a command
	// (non-interactive shell), so it doesn't count.
	if found == notFoundMarker || strings.HasPrefix(found, "alias ") {
		result.Satisfied = false
		return result, nil
	}

	result.Satisfied = true
	result.Path = found
	return result, nil
}

// maxLookups is how many lookups CheckAll runs at once, each in an SSH session
// of its own, to avoid overwhelming the connection.
const maxLookups = 5

// oneAtATime is the context key of OneAtATime.
type oneAtATime struct{}

// OneAtATime returns a context with which CheckAll looks for one tool after
// another. It's for a connection that's also running commands: sshd allows 10
// sessions on one by default.
func OneAtATime(ctx context.Context) context.Context {
	return context.WithValue(ctx, oneAtATime{}, true)
}

func lookupsAtOnce(ctx context.Context) int {
	if ctx.Value(oneAtATime{}) != nil {
		return 1
	}
	return maxLookups
}

// CheckAll checks all requirements, using cache and parallel execution.
// Returns results for all requirements, including cached ones.
// Note: Individual check failures are recorded in CheckResult.Satisfied=false,
// not returned as errors. Errors are only returned for systemic failures (the
// host's shell or setup_commands failing).
func CheckAll(ctx context.Context, conn *host.Connection, reqs []string, cache *Cache) ([]CheckResult, error) {
	if len(reqs) == 0 {
		return nil, nil
	}

	results := make([]CheckResult, len(reqs))
	var toCheck []int // Indices of requirements not in cache

	// Check cache first
	for i, req := range reqs {
		if cached, ok := cache.Get(conn.Name, req); ok {
			results[i] = cached
		} else {
			toCheck = append(toCheck, i)
		}
	}

	// If everything was cached, return early
	if len(toCheck) == 0 {
		return results, nil
	}

	// Check uncached requirements in parallel with bounded concurrency.
	sem := make(chan struct{}, lookupsAtOnce(ctx))
	var wg sync.WaitGroup
	var mu sync.Mutex
	var setupErr error

	for _, idx := range toCheck {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			sem <- struct{}{}        // Acquire semaphore
			defer func() { <-sem }() // Release semaphore

			result, err := CheckRequirement(ctx, conn, reqs[i])

			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				if setupErr == nil {
					setupErr = err
				}
				return
			}
			results[i] = result
			cache.Set(conn.Name, reqs[i], result)
		}(idx)
	}

	wg.Wait()

	if setupErr != nil {
		return nil, setupErr
	}
	return results, nil
}

// FilterMissing returns only the unsatisfied requirements.
func FilterMissing(results []CheckResult) []CheckResult {
	var missing []CheckResult
	for _, r := range results {
		if !r.Satisfied {
			missing = append(missing, r)
		}
	}
	return missing
}

// FormatMissing creates a human-readable list of missing requirements.
func FormatMissing(missing []CheckResult) string {
	if len(missing) == 0 {
		return ""
	}

	var parts []string
	for _, m := range missing {
		if m.CanInstall {
			parts = append(parts, fmt.Sprintf("%s (can install)", m.Name))
		} else {
			parts = append(parts, m.Name)
		}
	}
	return strings.Join(parts, ", ")
}
