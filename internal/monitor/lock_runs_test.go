package monitor

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/lipgloss"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
)

// spaces matches runs of spaces and line breaks, which depend on the layout.
var spaces = regexp.MustCompile(`\s+`)

// heldFor is a time that reads as the duration for the next half a second.
func heldFor(d time.Duration) time.Time { return time.Now().Add(-d - 500*time.Millisecond) }

// sharedBy is a host with this many slots and a run for each command.
func sharedBy(slots int, commands ...string) *HostLockInfo {
	var runs []LockRun
	for i, command := range commands {
		runs = append(runs, LockRun{
			Holder:  fmt.Sprintf("mara@laptop (pid %d)", 10+i),
			Started: heldFor(90 * time.Minute),
			Command: command,
			Slots:   []int{i},
		})
	}
	return newHostLockInfo(slots, runs)
}

// runningModel is a dashboard of this size with the host "mini" running what
// lockInfo says.
func runningModel(width, height int, lockInfo *HostLockInfo) Model {
	m := NewModel(NewCollector(map[string]config.Host{"mini": {SSH: []string{"mini"}}}), time.Second, 0, nil)
	m.width, m.height = width, height
	m.updateHostResult(hostResultMsg{
		alias:    "mini",
		time:     time.Now(),
		metrics:  &HostMetrics{Timestamp: time.Now(), CPU: CPUMetrics{Percent: 10, Cores: 8}, RAM: RAMMetrics{UsedBytes: 1, TotalBytes: 2}},
		lockInfo: lockInfo,
	})
	return m
}

// cardHead returns the lines of the host's card above its metrics, without
// borders and padding, after checking that no line sticks out of the card.
func cardHead(t *testing.T, m Model) []string {
	t.Helper()
	lines := strings.Split(strings.TrimRight(plain(m.renderHostCards()), "\n"), "\n")
	for _, line := range lines {
		require.LessOrEqual(t, lipgloss.Width(line), m.width, "line %q", line)
		require.Equal(t, lipgloss.Width(lines[0]), lipgloss.Width(line), "line %q breaks the card", line)
	}
	var head []string
	for _, line := range lines[1:] {
		if strings.Contains(line, "──") {
			break
		}
		head = append(head, strings.TrimSpace(strings.Trim(strings.TrimSpace(line), "│┃")))
	}
	return head
}

func TestCard_RunsThatShareAHost(t *testing.T) {
	commands := []string{"make lint", "go test ./...", "make build", "make docs", "make e", "make f", "make g"}
	for _, tt := range []struct {
		name          string
		width, height int
		commands      []string
		want          []string
	}{
		{"wide", 130, 30, commands[:2], []string{"running 2/8 slots", "> make lint 90m", "> go test ./... 90m"}},
		{"compact", 80, 30, commands[:2], []string{"running 2/8 slots", "> make lint 90m", "> go test ./... 90m"}},
		{"as many as fit", 130, 30, commands[:3], []string{"running 3/8 slots", "> make lint 90m", "> go test ./... 90m", "> make build 90m"}},
		{"one too many", 130, 30, commands[:4], []string{"running 4/8 slots", "> make lint 90m", "> go test ./... 90m", "> make build 90m", "+1 more"}},
		{"tall terminal", 130, 50, commands, []string{"running 7/8 slots", "> make lint 90m", "> go test ./... 90m", "> make build 90m", "> make docs 90m", "> make e 90m", "> make f 90m", "+1 more"}},
		{"minimal", 40, 30, commands[:2], []string{"mini 2/8 slots"}},
		{"too narrow for the slots", 16, 30, commands[:2], []string{"mini"}},
		{"only the first line of a script", 130, 30, []string{"\n  set -e \necho 2"}, []string{"running 1/8 slots", "> set -e 90m"}},
		{"no command", 130, 30, []string{""}, []string{"running 1/8 slots", "> mara@laptop (pid 10) 90m"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			head := cardHead(t, runningModel(tt.width, tt.height, sharedBy(8, tt.commands...)))
			require.Len(t, head, len(tt.want), "%q", head)
			for i, want := range tt.want {
				assert.True(t, strings.HasSuffix(spaces.ReplaceAllString(head[i], " "), want), "line %q, want %q", head[i], want)
			}
		})
	}
}

// A command too long for the card is cut by its width on screen, and the duration
// stays.
func TestCard_LongCommandIsCutToTheCard(t *testing.T) {
	head := cardHead(t, runningModel(40+BreakpointCompact, 30, sharedBy(4, strings.Repeat("テスト", 30))))
	require.Len(t, head, 2)
	assert.Regexp(t, `^> (テスト)+.*\.\.\. +90m$`, head[1])

	line := runLine(LockRun{Command: "pytest tests/unit/test_login.py", Started: heldFor(time.Minute)}, 24)
	assert.Equal(t, "  > pytest tests/u... 1m", line, "24 columns")
}

// With one run that has the whole host the card and the detail view are as they
// are without slots.
func TestRunWithTheWholeHost_LooksAsBefore(t *testing.T) {
	m := runningModel(130, 30, sharedBy(1, "make bench"))
	head := cardHead(t, m)
	require.Len(t, head, 2, "%q", head)
	assert.Contains(t, head[0], "mini - running 90m")
	assert.Equal(t, "> make bench", head[1])

	m.viewMode = ViewDetail
	detail := plain(m.renderDashboard())
	assert.Contains(t, detail, "> make bench")
	assert.NotContains(t, detail, "Runs")
	assert.NotContains(t, detail, "slot")
}

func TestDetail_ListsEveryRunInFull(t *testing.T) {
	long := "pytest " + strings.Repeat("tests/unit/test_login.py ", 12) + "--last"
	commands := []string{long, "set -e\necho 'two'", "three", "four", "five", "six", "seven", ""}
	for _, width := range []int{30, 60, 200} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			m := runningModel(width, 30, sharedBy(9, commands...))
			m.viewMode = ViewDetail

			detail := plain(m.renderDashboard())

			_, section, found := strings.Cut(detail, "╭─ Runs ")
			require.True(t, found, detail)
			section, _, _ = strings.Cut(section, "╰")
			header, body, _ := strings.Cut(section, "\n")
			assert.Contains(t, header, " 8/9 slots ╮")
			text := spaces.ReplaceAllString(strings.ReplaceAll(body, "│", " "), " ")
			for i, command := range commands {
				entry := fmt.Sprintf("slot %d · 90m · mara@laptop (pid %d) %s", i, 10+i, command)
				if width == 30 {
					entry = command // the line above it is cut
				}
				assert.Contains(t, text, strings.TrimSpace(strings.Join(strings.Fields(entry), " ")))
			}
			lines := strings.Split(strings.TrimRight(body, " \n"), "\n")
			border := lipgloss.Width(strings.TrimRight(lines[0], " "))
			for _, line := range lines {
				assert.Equal(t, border, lipgloss.Width(strings.TrimRight(line, " ")), "line %q breaks the section", line)
			}
		})
	}
}

func TestRunSummary(t *testing.T) {
	run := LockRun{Holder: "mara@laptop (pid 12)", Started: heldFor(150 * time.Second), Slots: []int{0, 2}}
	assert.Equal(t, "slot 0, 2  ·  2m30s  ·  mara@laptop (pid 12)", runSummary(run))
	assert.Equal(t, "slot 3  ·  unknown", runSummary(LockRun{Holder: "unknown", Slots: []int{3}}))
}
