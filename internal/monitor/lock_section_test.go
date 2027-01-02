package monitor

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/lock"
)

// sharedLockStale is lock.stale in the tests of shared hosts.
const sharedLockStale = 5 * time.Minute

// placeholderJSON is the info.json that stands for all the runs of a shared
// host, as the run that opened it writes it.
const placeholderJSON = `{"user":"mara","hostname":"opener","started":"2026-01-12T15:00:00Z","pid":0,"command":"shared by several rr runs","shared":4}`

// runInfo is the info.json of a run that mara started on the machine "laptop".
func runInfo(t *testing.T, command string, started time.Time, change func(*lock.LockInfo)) string {
	t.Helper()
	info := lock.LockInfo{User: "mara", Hostname: "laptop", PID: 12, Command: command, Started: started}
	if change != nil {
		change(&info)
	}
	data, err := json.Marshal(info)
	require.NoError(t, err)
	return string(data)
}

// lockStart is a time some time ago as info.json gives it back.
func lockStart(ago time.Duration) time.Time {
	return time.Now().Add(-ago).Truncate(time.Second).UTC()
}

func TestParseLockSection_Shared(t *testing.T) {
	older, newer := lockStart(2*time.Hour), lockStart(time.Minute)
	stopping := func(info *lock.LockInfo) { info.Stopping = true }
	build := LockRun{Holder: "mara@laptop (pid 12)", Command: "make build", Started: older, Slots: []int{0, 2}}
	test := LockRun{Holder: "mara@laptop (pid 12)", Command: "go test ./...", Started: newer, Slots: []int{1}}
	unknown := LockRun{Holder: "unknown", Slots: []int{3}}
	buildLine := "run busy 1000 1010 2,0 " + runInfo(t, "make build", older, nil) + "\n"
	testLine := "run busy 1000 1010 1 " + runInfo(t, "go test ./...", newer, nil) + "\n"

	for _, tt := range []struct {
		name    string
		section string
		slots   int
		want    []LockRun
	}{
		{"one run", "shared 4\n" + testLine, 4, []LockRun{test}},
		{"longest-running first", "shared 4\n" + testLine + buildLine, 4, []LockRun{build, test}},
		{"no runs, as when the host is being opened", "shared 4\n", 0, nil},
		{"stale run", "shared 4\n" + buildLine + "run busy 1000 1301 1 " + runInfo(t, "x", newer, nil), 4, []LockRun{build}},
		{"almost stale run", "shared 4\nrun busy 1000 1300 1 " + runInfo(t, "go test ./...", newer, nil), 4, []LockRun{test}},
		{"no heartbeat, started recently", "shared 4\nrun busy ? 1010 1 " + runInfo(t, "go test ./...", newer, nil), 4, []LockRun{test}},
		{"no heartbeat, started long ago", "shared 4\nrun busy ? 1010 1 " + runInfo(t, "x", older, nil), 0, nil},
		{"ended run", "shared 4\nrun idle 1000 1010 1 " + runInfo(t, "x", newer, stopping) + "\n" + buildLine, 4, []LockRun{build}},
		{"ended run whose command still runs", "shared 4\nrun busy 1000 1010 1 " + runInfo(t, "go test ./...", newer, stopping), 4, []LockRun{test}},
		{"live run between two commands", "shared 4\nrun idle 1000 1010 1 " + runInfo(t, "go test ./...", newer, nil), 4, []LockRun{test}},
		{"unreadable info counts", "shared 4\nrun idle 1000 1010 3 not json {\n" + buildLine, 4, []LockRun{build, unknown}},
		{"unreadable info, stale", "shared 4\nrun idle 1000 1301 3 ?", 0, nil},
		{"unreadable info, no heartbeat", "shared 4\nrun idle ? 1010 3 ?", 4, []LockRun{unknown}},
		{"output cut off inside info", "shared 4\n" + buildLine + `run busy 1000 1010 3 {"user":"ma`, 4, []LockRun{build, unknown}},
		{"output cut off before info", "shared 4\n" + buildLine + "run busy 1000 10", 4, []LockRun{build}},
		{"lines that aren't a run's", "shared 4\ngarbage\n\n" + buildLine, 4, []LockRun{build}},
		{"unreadable capacity", "shared \n" + buildLine, 2, []LockRun{build}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := NewCollector(map[string]config.Host{})
			c.SetLockConfig(config.LockConfig{Stale: sharedLockStale})

			got := c.parseLockSection(tt.section)

			if tt.want == nil {
				assert.Nil(t, got)
				return
			}
			require.NotNil(t, got)
			used := 0
			for _, run := range tt.want {
				used += len(run.Slots)
			}
			assert.Equal(t, &HostLockInfo{
				IsLocked: true, Holder: tt.want[0].Holder, Started: tt.want[0].Started, Command: tt.want[0].Command,
				Slots: tt.slots, SlotsUsed: used, Runs: tt.want,
			}, got)
		})
	}
}

// With lock.stale at 0 a silent run keeps its host, as it does for the runs that
// want it.
func TestParseLockSection_NeverStale(t *testing.T) {
	started := lockStart(3 * time.Hour)
	silent := runInfo(t, "make bench", started, nil)
	for name, section := range map[string]string{
		"whole host": "heartbeat 1000 9999\n" + silent,
		"shared":     "shared 4\nrun busy 1000 9999 0 " + silent,
	} {
		t.Run(name, func(t *testing.T) {
			c := NewCollector(map[string]config.Host{})
			c.SetLockConfig(config.LockConfig{Stale: 0})

			got := c.parseLockSection(section)

			require.NotNil(t, got)
			assert.Equal(t, "make bench", got.Command)
		})
	}
}

// One run with the whole host is listed too, on slot 0 of 1, which is what its
// commands get in RR_SLOT and RR_SLOTS.
func TestParseLockSection_WholeHostIsOneRun(t *testing.T) {
	started := lockStart(time.Minute)
	c := NewCollector(map[string]config.Host{})

	got := c.parseLockSection("heartbeat 1000 1010\n" + runInfo(t, "make bench", started, nil))

	run := LockRun{Holder: "mara@laptop (pid 12)", Command: "make bench", Started: started, Slots: []int{0}}
	assert.Equal(t, &HostLockInfo{
		IsLocked: true, Holder: run.Holder, Started: started, Command: run.Command, Slots: 1, SlotsUsed: 1, Runs: []LockRun{run},
	}, got)
}

// A separator line that a file in the lock contains doesn't end the section.
func TestParseOutput_SeparatorInsideTheLockSection(t *testing.T) {
	before := strings.Repeat(OutputSeparator+"\n", linuxLockSection)
	line := "run busy 1000 1010 1 " + runInfo(t, "make build", lockStart(time.Minute), nil)
	c := NewCollector(map[string]config.Host{})

	_, got := c.parseOutput("mini", PlatformLinux, before+"shared 4\nrun busy 1000 1010 0 cut ---\n"+line+"\n")

	require.NotNil(t, got)
	assert.Len(t, got.Runs, 2)
	assert.Equal(t, "make build", got.Command)
}
