package cli

// What rr ps prints with --pretty.

import (
	stderrors "errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/ui"
)

// writePsText prints one line per host, then the runs that share it, then those
// that wait for it in order.
func writePsText(w io.Writer, answers []PsHost) error {
	var text strings.Builder
	for i := range answers {
		answer := &answers[i]
		text.WriteString(psHostLine(answer) + "\n")
		if answer.isShared() {
			for j := range answer.Holders {
				text.WriteString("    " + psHolderLine(&answer.Holders[j]) + "\n")
			}
		}
		for j := range answer.Waiting {
			text.WriteString("    " + psWaitingLine(&answer.Waiting[j], answer.hasSlots() || answer.configured > 1) + "\n")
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
	case answer.isShared():
		return fmt.Sprintf("%s %s: busy, %d of %d slots used", colorize(ui.SymbolProgress, ui.ColorWarning), answer.Name,
			answer.slotsUsed(), *answer.Slots)
	case answer.Holder == nil:
		return fmt.Sprintf("%s %s: busy, but its lock doesn't say who holds it", colorize(ui.SymbolProgress, ui.ColorWarning), answer.Name)
	default:
		return fmt.Sprintf("%s %s: busy%s: %s", colorize(ui.SymbolProgress, ui.ColorWarning), answer.Name,
			psAge(answer.Holder), describePsRun(answer.Holder))
	}
}

// isShared reports whether the host's slots are given out one by one, and not
// all to one run.
func (h *PsHost) isShared() bool {
	return len(h.Holders) > 0 && h.hasSlots()
}

// hasSlots reports whether several runs can use the host at once as it is now.
func (h *PsHost) hasSlots() bool { return h.Slots != nil && *h.Slots > 1 }

func (h *PsHost) slotsUsed() int {
	used := 0
	for i := range h.Holders {
		used += len(h.Holders[i].Slots)
	}
	return used
}

// psHolderLine is the line in --pretty of a run that shares a host.
func psHolderLine(run *PsHolder) string {
	return fmt.Sprintf("%s%s: %s", slotNames(run.Slots), psAge(&run.PsRun), describePsRun(&run.PsRun))
}

// slotNames is a run's slots as in "slot 2" or "slots 0, 3".
func slotNames(slots []int) string {
	word := "slots"
	if len(slots) == 1 {
		word = "slot"
	}
	return word + " " + joinNumbers(slots)
}

// joinNumbers lists numbers as in "0, 3".
func joinNumbers(numbers []int) string {
	texts := make([]string, len(numbers))
	for i, n := range numbers {
		texts[i] = strconv.Itoa(n)
	}
	return strings.Join(texts, ", ")
}

// psWaitingLine is a waiting run's line in --pretty. On a host with slots it says
// when the run needs all of them free, because that keeps others off a free one.
func psWaitingLine(run *PsWaitingRun, hasSlots bool) string {
	verb := "waiting"
	if run.Resuming {
		verb = "waiting to resume"
	}
	needs := ""
	if hasSlots && run.Exclusive {
		needs = ", needs an empty host"
	}
	return fmt.Sprintf("%s%s%s: %s", verb, psAge(&run.PsRun), needs, describePsRun(&run.PsRun))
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
	if *run == (PsRun{}) {
		return "a run that doesn't say whose it is"
	}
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
