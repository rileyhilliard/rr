package script

import (
	"crypto/rand"
	"embed"
	"fmt"
	"io/fs"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/rileyhilliard/rr/internal/util"
	"github.com/rileyhilliard/rr/pkg/sshutil"
)

//go:embed lib/*.sh commands/*.sh
var files embed.FS

// sources are the scripts by path, as they're sent: without the lines that are only
// a comment.
var sources = sync.OnceValue(func() map[string]string {
	texts := map[string]string{}
	err := fs.WalkDir(files, ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		text, err := files.ReadFile(path)
		texts[path] = withoutComments(string(text))
		return err
	})
	if err != nil {
		panic(err) // they're in the binary
	}
	return texts
})

func withoutComments(text string) string {
	var kept strings.Builder
	for line := range strings.Lines(text) {
		if code := strings.TrimSpace(line); code != "" && !strings.HasPrefix(code, "#") {
			kept.WriteString(line)
		}
	}
	return kept.String()
}

// The libraries that commands are made of, in lib/. Each says what it needs.
const (
	ageLib        = "age"
	checkLib      = "check"
	comingBackLib = "coming_back"
	guardLib      = "guard"
	infoLib       = "info"
	lockLib       = "lock"
	mutexLib      = "mutex"
	queueLib      = "queue"
	realDirLib    = "real_dir"
	runLib        = "run"
	stateLib      = "state"
	ticketLib     = "ticket"
)

// command is a shell command that runs commands/<name>.sh with libs, and with what
// defined gives it. It works in dash, bash, zsh and sh, with GNU and BSD tools.
//
// The first line does nothing. It names the command for whoever sees it: in rr's
// debug output, in a host's process list, or in a test that stands in for a host.
//
// Everything a script uses is defined, also when it's empty: a login shell could have
// a variable of the same name.
func (h Host) command(name string, libs []string, defined ...definition) string {
	var cmd strings.Builder
	cmd.WriteString(namePrefix + name + "\n")
	cmd.WriteString("set +C\n") // a login shell can be set to refuse to write over a file (noclobber)
	for _, d := range append(h.settings(), defined...) {
		cmd.WriteString(string(d) + "\n")
	}
	for _, lib := range libs {
		cmd.WriteString(sources()["lib/"+lib+".sh"])
	}
	cmd.WriteString(sources()["commands/"+name+".sh"])
	return cmd.String()
}

// underMutex is command for one that changes a shared lock, and so takes the mutex. Its exit code stays what it is
// through the release.
func (h Host) underMutex(name string, libs []string, defined ...definition) string {
	defined = append([]definition{
		definition("mutex_id=" + rand.Text() + ".$$"),
		`scratch="$base/rr.scratch.$mutex_id"`,
		seconds("mutex_wait", h.MutexWait),
		seconds("mutex_grace", h.MutexGrace),
		seconds("mutex_tolerance", mutexTolerance),
		number("mutex_busy", ExitBusy),
		number("mutex_failed", ExitFailed),
	}, defined...)
	return h.command(name, append([]string{mutexLib, ageLib, guardLib, lockLib}, libs...), defined...) + lastLine
}

// lastLine is there because a shell can run its last command in its own place, and then
// it has no end at which to free the mutex.
const lastLine = "exit"

// namePrefix comes before a command's name on its first line.
const namePrefix = ": rr-lock "

// settings are what every command has.
func (h Host) settings() []definition {
	return []definition{
		path("base", h.Dir), path("lock", h.LockDir()), path("queue", h.QueueDir()),

		number("held", ExitHeld), number("failed", ExitFailed), number("busy", ExitBusy),
		number("gave_back", ExitGaveBack), number("cannot_give_back", ExitCannotGiveBack),
		number("claim_failed", ExitClaimFailed), number("same_dir", ExitSameDir), number("no_slot", ExitNoSlot),
		number("last_slot", ExitLastSlot), number("unknown_dir", ExitUnknownDir),
		number("jobs_running", sshutil.JobsRunning), number("jobs_stopped", sshutil.JobsStopped),

		number("limit", maxInfoBytes), number("ticket_limit", maxTicketBytes),
		seconds("guard_ttl", h.RemovalGuard), seconds("ticket_ttl", h.TicketTTL),
		seconds("close_wait", closeWait), seconds("removal_wait", RemovalWait),
	}
}

// definition is a shell variable or function.
type definition string

// text is for any value, which comes out as it is.
func text(name, value string) definition {
	return definition(name + "=" + util.ShellQuote(value))
}

// path is for a path from the config, which can have a $HOME in it for the host to
// fill in.
func path(name, value string) definition {
	return definition(fmt.Sprintf("%s=%q", name, value))
}

func number[T int | int64](name string, value T) definition {
	return definition(fmt.Sprintf("%s=%d", name, value))
}

func seconds(name string, value time.Duration) definition {
	return number(name, int64(value.Seconds()))
}

// flag is empty for false.
func flag(name string, on bool) definition {
	if on {
		return number(name, 1)
	}
	return text(name, "")
}

// function does body, or nothing when that's empty.
func function(name, body string) definition {
	if body == "" {
		body = ":"
	}
	return definition(name + "() {\n" + body + "\n}")
}

// holder is the info.json that a run has to have. It's compared with "$(cat FILE)", which
// leaves out the line breaks at the end.
func holder(info []byte) definition {
	return text("holder", strings.TrimRight(string(info), "\n"))
}

// staleAfter is the age in seconds that a run's last sign of life has to be over.
// Without a limit that's any age, even a negative one: a host clock that was set back
// must not keep a run from releasing its lock.
func staleAfter(limit time.Duration) definition {
	if limit <= 0 {
		return number("stale_after", math.MinInt32)
	}
	return seconds("stale_after", limit)
}
