package integration

// What the commands of the host slots tests write down on the host, and the
// check that reads it. The host's own record of what ran beside what is the
// proof these tests want: it doesn't depend on what rr says about itself.

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// slotJobScript is the command the tests run, `job NAME [SECONDS]`, kept beside
// the journal it writes. Without seconds it runs until the file go.NAME is
// there, or the whole directory is gone, so that no test leaves one behind.
//
// Each line is one append, so the order of lines is the order things happened
// in. A killed job can't write its end. That's why a job also writes down which
// earlier ones are still alive once its own start is in the journal: those
// overlap with it for certain.
const slotJobScript = `base=${0%/*} name=$1 seconds=$2
journal=$base/journal
echo "start|$name|$$|${RR_SLOT-}|${RR_SLOTS-}|$(pwd -P)" >>"$journal"
awk -F'|' '$1 == "start" { pid[$2] = $3 } $1 == "end" { delete pid[$2] } END { for (n in pid) print n, pid[n] }' "$journal" |
  while read -r other pid; do
    [ "$other" = "$name" ] && continue
    case "$(ps -o stat= -p "$pid")" in
      ''|Z*) ;;
      *) echo "saw|$name|$other" >>"$journal" ;;
    esac
  done
if [ -n "$seconds" ]; then
  sleep "$seconds"
else
  while [ -d "$base" ] && [ ! -e "$base/go.$name" ]; do sleep 0.1; done
fi
echo "end|$name" >>"$journal"
`

// slotJob is one command in the journal.
type slotJob struct {
	name string
	pid  string
	// slot and slots are RR_SLOT and RR_SLOTS. Both are 0 when they aren't set,
	// which is how it is under an rr without slots.
	slot, slots int
	dir         string
	started     int // its line in the journal
	ended       int // the same, 0 when it didn't get to its end
	saw         []string
}

// run is the rr run the job belongs to: all of its name, or what's before the
// slash for a subtask.
func (j *slotJob) run() string {
	run, _, _ := strings.Cut(j.name, "/")
	return run
}

// parseSlotJournal returns the jobs in the order they started.
func parseSlotJournal(journal string) ([]*slotJob, error) {
	var jobs []*slotJob
	byName := map[string]*slotJob{}
	for i, line := range strings.Split(strings.TrimSpace(journal), "\n") {
		if line == "" {
			continue
		}
		at := i + 1
		fields := strings.SplitN(line, "|", 6)
		switch {
		case fields[0] == "start" && len(fields) == 6 && byName[fields[1]] == nil:
			job := &slotJob{name: fields[1], pid: fields[2], dir: fields[5], started: at}
			if fields[3]+fields[4] != "" {
				var slotErr, slotsErr error
				job.slot, slotErr = strconv.Atoi(fields[3])
				job.slots, slotsErr = strconv.Atoi(fields[4])
				if slotErr != nil || slotsErr != nil {
					return nil, fmt.Errorf("journal line %d has no slot numbers: %q", at, line)
				}
			}
			jobs = append(jobs, job)
			byName[job.name] = job
		case fields[0] == "saw" && len(fields) == 3 && byName[fields[1]] != nil:
			byName[fields[1]].saw = append(byName[fields[1]].saw, fields[2])
		case fields[0] == "end" && len(fields) == 2 && byName[fields[1]] != nil:
			byName[fields[1]].ended = at
		default:
			return nil, fmt.Errorf("journal line %d makes no sense: %q", at, line)
		}
	}
	return jobs, nil
}

// overlap reports whether the two ran at the same time.
func overlap(a, b *slotJob) bool {
	first, second := a, b
	if b.started < a.started {
		first, second = b, a
	}
	return first.ended > second.started || slices.Contains(second.saw, first.name)
}

// slotViolations lists everything in the journal that host slots rule out: two
// jobs in one slot, a job beside one that has the whole host, a slot the host
// doesn't have, and two runs in directories that are the same or inside each
// other.
func slotViolations(jobs []*slotJob) []string {
	var found []string
	report := func(format string, args ...any) { found = append(found, fmt.Sprintf(format, args...)) }
	for i, b := range jobs {
		if b.slot < 0 || b.slot > max(b.slots-1, 0) {
			report("%s has slot %d of %d", b.name, b.slot, b.slots)
		}
		for _, a := range jobs[:i] {
			if !overlap(a, b) {
				continue
			}
			switch {
			case a.slots < 2 || b.slots < 2:
				report("%s and %s overlap, and one of them has the whole host", a.name, b.name)
			case a.slots != b.slots:
				report("%s and %s overlap at %d and %d slots", a.name, b.name, a.slots, b.slots)
			case a.slot == b.slot:
				report("%s and %s both have slot %d", a.name, b.name, a.slot)
			}
			if a.run() != b.run() && (strings.HasPrefix(a.dir+"/", b.dir+"/") || strings.HasPrefix(b.dir+"/", a.dir+"/")) {
				report("%s and %s overlap in %s and %s", a.name, b.name, a.dir, b.dir)
			}
		}
	}
	return found
}

// mostAtOnce is how many jobs ran at the same time at the busiest moment. It
// takes only jobs that got to their end.
func mostAtOnce(jobs []*slotJob) int {
	most := 0
	for _, job := range jobs {
		running := 1
		for _, other := range jobs {
			if other.started < job.started && other.ended > job.started {
				running++
			}
		}
		most = max(most, running)
	}
	return most
}

// The check has to find each thing it's there for, or every test that relies on
// it passes for nothing.
func TestSlotJournal_FindsWhatSlotsRuleOut(t *testing.T) {
	for _, tt := range []struct {
		name    string
		journal string
		want    []string
	}{
		{"two slots at once", "start|a|1|0|2|/w/a\nstart|b|2|1|2|/w/ab\nsaw|b|a\nend|a\nend|b", nil},
		{"one slot after the other", "start|a|1|0|2|/w/a\nend|a\nstart|b|2|0|2|/w/a\nend|b", nil},
		{"one slot twice", "start|a|1|0|2|/w/a\nstart|b|2|0|2|/w/b\nend|a\nend|b", []string{"a and b both have slot 0"}},
		{"beside an exclusive run", "start|a|1|0|2|/w/a\nstart|b|2|0|1|/w/b\nend|a\nend|b",
			[]string{"a and b overlap, and one of them has the whole host"}},
		{"beside an rr without slots", "start|a|1|||/w/a\nstart|b|2|1|2|/w/b\nend|a\nend|b",
			[]string{"a and b overlap, and one of them has the whole host"}},
		{"at two capacities", "start|a|1|0|2|/w/a\nstart|b|2|1|3|/w/b\nend|a\nend|b", []string{"a and b overlap at 2 and 3 slots"}},
		{"a slot too many", "start|a|1|2|2|/w/a\nend|a", []string{"a has slot 2 of 2"}},
		{"one directory inside the other", "start|a|1|0|2|/w/a/b\nstart|b|2|1|2|/w/a\nend|a\nend|b",
			[]string{"a and b overlap in /w/a/b and /w/a"}},
		{"subtasks of one run share their directory", "start|a/1|1|0|2|/w/a\nstart|a/2|2|1|2|/w/a\nend|a/1\nend|a/2", nil},
		{"a killed one that was still there", "start|a|1|0|2|/w/a\nstart|b|2|0|2|/w/b\nsaw|b|a\nend|b", []string{"a and b both have slot 0"}},
		{"a killed one that was gone", "start|a|1|0|2|/w/a\nstart|b|2|0|2|/w/a\nend|b", nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			jobs, err := parseSlotJournal(tt.journal)
			require.NoError(t, err)
			assert.Equal(t, tt.want, slotViolations(jobs))
		})
	}
}
