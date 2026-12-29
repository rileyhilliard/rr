package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/logins"
)

// A pipe may hide every refusal. Keep a loop from filling its log at CPU speed.
const refusalDelay = time.Second

type lookRefusal struct {
	error
	retrySeconds int
}

func (r *lookRefusal) Unwrap() error { return r.error }

// Count one look per host, even if status probes all of its addresses.
// Projects with different names for the same first SSH entry share a limit.
func checkLooks(command logins.LookCommand, order []string, hosts map[string]config.Host) error {
	names := make(map[string]string)
	var aliases []string
	for _, name := range order {
		h := hosts[name]
		if h.Local {
			continue
		}
		alias := name
		if len(h.SSH) > 0 {
			alias = h.SSH[0]
		}
		if _, seen := names[alias]; !seen {
			names[alias] = name
			aliases = append(aliases, alias)
		}
	}
	hit := logins.Default.Look(command, aliases)
	if hit.Total == 0 {
		return nil
	}
	time.Sleep(refusalDelay)
	err := errors.New(errors.ErrRateLimited,
		fmt.Sprintf("rr commands on this machine have checked '%s' %d times in the last minute, %d of them with '%s'. Each check logs in to the host again.",
			names[hit.Alias], hit.Total, hit.Count, hit.Command),
		"To record CPU, RAM and lock holders over time, use 'rr monitor --json --interval 5s --for 10m'. It logs in once per host. "+
			"To see how a run went, read details.timing and details.load in its result. "+
			"To wait for a free host, start the run. rr takes the first free host or queues unless local fallback applies.")
	left := max(0, hit.RetryAfter-refusalDelay)
	return &lookRefusal{err, int((left + time.Second - 1) / time.Second)}
}

// A consumer such as jq '.data.hosts[]' sees an empty list. Write the
// failure to stderr too, in one line, so the agent still gets the advice.
func reportLookRefusal(err error) int {
	if PrettyMode() {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	env := JSONEnvelope{Error: ErrorToJSON(err), Data: PsOutput{Hosts: []PsHost{}}}
	_ = json.NewEncoder(os.Stderr).Encode(env) // a closed stream doesn't preclude the other report
	_ = writeJSONEnvelope(os.Stdout, env)      // the command already failed
	return 1
}
