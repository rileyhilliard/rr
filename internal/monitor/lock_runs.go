package monitor

// Draws the runs that have a host: a line for each on its card, and a section in
// the detail view.

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/lipgloss"

	"github.com/rileyhilliard/rr/internal/lock"
)

// How many of the runs that share a host its card lists. The detail view has all.
const (
	cardRuns         = 3
	cardRunsExtended = 6 // on tall terminals
)

// minRunWidth is the least room that the command gets on a card. Narrower cards
// don't list any.
const minRunWidth = 10

// sharedLock returns who has host when runs share its slots, otherwise nil.
func (m Model) sharedLock(host string) *HostLockInfo {
	lockInfo := m.lockInfo[host]
	if lockInfo == nil || !lockInfo.IsLocked || !lockInfo.Shared() {
		return nil
	}
	return lockInfo
}

// cardRunCount returns how many runs a card lists.
func (m Model) cardRunCount() int {
	if m.CanShowExtendedInfo() {
		return cardRunsExtended
	}
	return cardRuns
}

// renderRunLines renders what runs on a host, in lines of at most width: the
// command of the run that has all of it, or a line for each run that shares it,
// as far as the card has room.
func (m Model) renderRunLines(host string, width int) []string {
	lockInfo := m.sharedLock(host)
	if lockInfo == nil {
		if line := m.renderCommandLine(host, width); line != "" {
			return []string{line}
		}
		return nil
	}

	style := lipgloss.NewStyle().Foreground(ColorTextMuted)
	shown := min(len(lockInfo.Runs), m.cardRunCount())
	var lines []string
	for _, run := range lockInfo.Runs[:shown] {
		if line := runLine(run, width); line != "" {
			lines = append(lines, style.Render(line))
		}
	}
	if more := len(lockInfo.Runs) - shown; more > 0 {
		lines = append(lines, style.Render(fmt.Sprintf("    +%d more", more)))
	}
	return lines
}

// runLine is a run's command, cut to fit, with its duration at the right edge.
// It's empty when width leaves no room for that.
func runLine(run LockRun, width int) string {
	const marker = "  > "
	duration := run.FormatDuration()
	room := width - len(marker) - len(duration) - 1
	if room < minRunWidth {
		return ""
	}
	command := cutToWidth(lock.ShortCommand(run.title()), room)
	return marker + padToWidth(command, room) + " " + duration
}

// title is what the run is listed under: its command, or whose it is when that
// isn't known.
func (r LockRun) title() string {
	if strings.TrimSpace(r.Command) == "" {
		return r.Holder
	}
	return r.Command
}

// cutToWidth cuts s, which is one line, to the columns it may take on screen,
// with "..." for what's missing.
func cutToWidth(s string, width int) string {
	const ellipsis = "..."
	if lipgloss.Width(s) <= width {
		return s
	}
	return lipgloss.NewStyle().MaxWidth(width-len(ellipsis)).Render(s) + ellipsis
}

// renderDetailRunsSection lists every run that shares a host, each with its
// slots, duration, owner and whole command.
func renderDetailRunsSection(lockInfo *HostLockInfo, width int) string {
	const indent = "  "
	room := width - 4 // the section's borders and padding
	lines := []string{SectionHeader("Runs", lockInfo.SlotUse(), width)}
	for _, run := range lockInfo.Runs {
		lines = append(lines, SectionContentLine(LabelStyle.Render(cutToWidth(runSummary(run), room)), width))
		if strings.TrimSpace(run.Command) == "" {
			continue
		}
		wrapped := lipgloss.NewStyle().Width(room - len(indent)).Render(strings.TrimSpace(run.Command))
		for line := range strings.SplitSeq(wrapped, "\n") {
			lines = append(lines, SectionContentLine(indent+line, width))
		}
	}
	lines = append(lines, SectionFooter(width))
	return strings.Join(lines, "\n")
}

// runSummary says which slots a run has, for how long, and whose it is, as in
// "slot 0, 2  ·  2m30s  ·  riley@laptop (pid 12)".
func runSummary(run LockRun) string {
	slots := make([]string, len(run.Slots))
	for i, slot := range run.Slots {
		slots[i] = formatInt(slot)
	}
	parts := []string{"slot " + strings.Join(slots, ", ")}
	if duration := run.FormatDuration(); duration != "" {
		parts = append(parts, duration)
	}
	return strings.Join(append(parts, run.Holder), "  ·  ")
}
