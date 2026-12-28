package cli

// What rr ps prints with --pretty.

import (
	stderrors "errors"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode"

	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/ui"
)

// writePsText prints one line per host, then its waiting runs in order.
func writePsText(w io.Writer, answers []PsHost) error {
	var text strings.Builder
	for i := range answers {
		answer := &answers[i]
		text.WriteString(psHostLine(answer) + "\n")
		for j := range answer.Waiting {
			text.WriteString("    " + psWaitingLine(&answer.Waiting[j]) + "\n")
		}
		if answer.cause != nil && answer.Status != psUnreachable {
			text.WriteString("    can't tell who is waiting: " + shortCause(answer.cause) + "\n")
		}
	}
	_, err := io.WriteString(w, text.String())
	return err
}

// psHostLine is a host's own line in --pretty.
func psHostLine(answer *PsHost) string {
	switch {
	case answer.Status == psUnreachable:
		return fmt.Sprintf("%s %s: unreachable: %s", colorize(ui.SymbolUnreachable, ui.ColorError), answer.Name, shortCause(answer.cause))
	case answer.Status == psFree:
		return fmt.Sprintf("%s %s: free", colorize(ui.SymbolPending, ui.ColorSuccess), answer.Name)
	case answer.Holder == nil:
		return fmt.Sprintf("%s %s: busy, but its lock doesn't say who holds it", colorize(ui.SymbolProgress, ui.ColorWarning), answer.Name)
	default:
		return fmt.Sprintf("%s %s: busy%s: %s", colorize(ui.SymbolProgress, ui.ColorWarning), answer.Name,
			psAge(answer.Holder), describePsRun(answer.Holder))
	}
}

// psWaitingLine is a waiting run's line in --pretty.
func psWaitingLine(run *PsWaitingRun) string {
	verb := "waiting"
	if run.Resuming {
		verb = "waiting to resume"
	}
	return fmt.Sprintf("%s%s: %s", verb, psAge(&run.PsRun), describePsRun(&run.PsRun))
}

// psAge is a run's age like " for 3m12s", or "" when it's unknown.
func psAge(run *PsRun) string {
	if run.AgeS == nil {
		return ""
	}
	return " for " + (time.Duration(*run.AgeS) * time.Second).String()
}

// psCommandWidth is how much of a command --pretty shows.
const psCommandWidth = 80

// describePsRun says what a run is, who started it and where it works.
func describePsRun(run *PsRun) string {
	what := "a run"
	if run.Command != "" {
		what = "'" + truncateCell(printableLine(run.Command), psCommandWidth) + "'"
	}
	if run.User != "" || run.Hostname != "" {
		what += " by " + printableLine(run.User+"@"+run.Hostname)
	}
	what += fmt.Sprintf(" (pid %d", run.PID)
	if run.SameMachine {
		what += ", this machine"
	}
	what += ")"
	if run.Dir != "" {
		what += " in " + printableLine(run.Dir)
	}
	return what
}

// printableLine puts text another run wrote on one line and drops control
// characters, which could otherwise move the reader's cursor.
func printableLine(text string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return -1
	}, strings.Join(strings.Fields(text), " "))
}

// shortCause is an error in a few words: why the connection failed when
// that's known, or else the error's message without its cause and advice.
func shortCause(err error) string {
	var probeErr *host.ProbeError
	if stderrors.As(err, &probeErr) {
		return probeErr.Summary()
	}
	var rrErr *errors.Error
	if stderrors.As(err, &rrErr) {
		return printableLine(rrErr.Message)
	}
	return printableLine(err.Error())
}
