package monitor

// The lock section of the batched metrics command: shell that prints which runs
// have the host, and the parser of what it prints.

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rileyhilliard/rr/internal/lock"
	"github.com/rileyhilliard/rr/pkg/sshutil"
)

// Limits on what the lock section prints, in case something else filled the
// lock directory.
const (
	maxLockInfoBytes = 64 * 1024 // of one info.json
	maxSharedRuns    = 64        // of the runs that share a host
)

// What the lines of the lock section start with.
const (
	// idleLine comes first when nothing that the run with the whole host started
	// is on record as running (see sshutil.CheckJobs).
	idleLine = "jobs idle"
	// heartbeatPrefix comes before that run's info.json: the file's mtime and
	// the host's current time, both in epoch seconds.
	heartbeatPrefix = "heartbeat "
	// sharedPrefix starts the only other form, for a host whose slots are shared:
	// the capacity, then a line for each run.
	sharedPrefix = "shared "
	// runPrefix starts a run's line: whether its jobs are idle, its info.json's
	// mtime, the host's time, its slots as in "0,2", and the info.json without
	// its line breaks. That's last, so nothing in it can be taken for a field.
	runPrefix = "run "
)

// runFields is how many fields a run's line has after runPrefix.
const runFields = 5

// unknownHolder is the holder of a run whose info.json can't be read.
const unknownHolder = "unknown"

// staleByDefault is when a lock counts as stale if the config doesn't say.
const staleByDefault = 30 * time.Minute

// lockScript prints the runs that have the host, given info.json's path, the lock
// directory, and the words of a sshutil.CheckJobs command up to its directory.
//
// A holder touches its info.json while it's alive, so the file's mtime against
// the host's own clock says whether it's live. Where stat fails, the heartbeat
// line is left out. GNU stat takes -c and BSD stat takes -f.
//
// A run that shares the host is in runs/. One that's gone by the time its files
// have been read is left out, and so is a retired one, which has lost the host.
//
// The ":" at the end is required: with no lock held, head fails, and a nonzero
// exit would fail the whole batched command.
var lockScript = strings.Join(strings.Fields(fmt.Sprintf(`
exec 2>/dev/null;
info=$1; lock=$2; shift 2;
touched() { stat -c %%Y "$1" || stat -f %%m "$1"; };
if [ -e "$lock/shared" ]; then
	echo "%[1]s$(head -c 20 "$lock/shared" | tr -cd 0-9)";
	left=%[2]d;
	for run in "$lock"/runs/*; do
		[ -d "$run" ] && [ ! -e "$run/retired" ] || continue;
		[ "$left" -gt 0 ] || break;
		left=$((left - 1));
		slots=;
		for slot in "$run"/slot.*; do [ -e "$slot" ] && slots="$slots,${slot##*/slot.}"; done;
		"$@" "$run" && jobs=idle || jobs=busy;
		at=$(touched "$run/info.json");
		content=$(head -c %[3]d "$run/info.json" | LC_ALL=C tr -d "\r\n");
		[ -e "$run/info.json" ] || continue;
		printf "%[4]s%%s %%s %%s %%s %%s\n" "$jobs" "${at:-?}" "$(date +%%s)" "${slots#,}" "${content:-?}";
	done;
else
	at=$(touched "$info") && echo "%[5]s$at $(date +%%s)";
	head -c %[3]d "$info";
fi;
:`, sharedPrefix, maxSharedRuns, maxLockInfoBytes, runPrefix, heartbeatPrefix)), " ")

// buildLockSection returns the trailing lock-check fragment of the batched
// command. The host's login shell runs that command and can be fish, which has
// no VAR=value assignment, so the script gets its own sh. What the script needs
// are arguments because fish reads quotes nested inside a quoted script
// differently. CheckJobs takes its directory as the last word, so without one it
// is a command that the script can add each run's directory to.
func buildLockSection(lockDir string) string {
	dir := shellQuote(lockDir)
	return fmt.Sprintf(`[ -d %s ] && [ ! -e %s ] && %s && echo %s; sh -c %s sh %s %s %s`,
		dir, shellQuote(lockDir+"/shared"), sshutil.CheckJobs(dir), shellQuote(idleLine),
		shellQuote(lockScript), shellQuote(lockDir+"/info.json"), dir, sshutil.CheckJobs(""))
}

// heldBy is a run's place in the lock, as the host tells it.
type heldBy struct {
	info  *lock.LockInfo // nil when unreadable
	beat  *time.Duration // how long ago it was last alive, nil when unknown
	idle  bool           // nothing it started is on record as running
	slots []int
}

// parseLockSection parses the lock section of the batched metrics output (see
// buildLockSection). Returns who has the host, or nil when nobody does.
func (c *Collector) parseLockSection(section string) *HostLockInfo {
	section, idle := strings.CutPrefix(strings.TrimSpace(section), idleLine)
	section = strings.TrimSpace(section)
	if shared, ok := strings.CutPrefix(section, sharedPrefix); ok {
		return c.parseSharedLock(shared)
	}

	beat, content := cutHeartbeat(section)
	info, err := lock.ParseLockInfo([]byte(content))
	if err != nil || isPlaceholder(content) {
		return nil
	}
	run := heldBy{info: info, beat: beat, idle: idle, slots: []int{0}}
	if !c.hasHost(run) {
		return nil
	}
	return newHostLockInfo(1, []LockRun{run.describe()})
}

// parseSharedLock parses what follows sharedPrefix. A line that isn't complete
// is left out.
func (c *Collector) parseSharedLock(shared string) *HostLockInfo {
	capacity, lines, _ := strings.Cut(shared, "\n")
	var runs []LockRun
	for line := range strings.Lines(lines) {
		if run, ok := parseRunLine(strings.TrimSpace(line)); ok && c.hasHost(run) {
			runs = append(runs, run.describe())
		}
	}
	if len(runs) == 0 {
		return nil
	}
	slots, err := strconv.Atoi(strings.TrimSpace(capacity))
	if err != nil {
		slots = 0 // unreadable: newHostLockInfo goes by the slots in use
	}
	return newHostLockInfo(slots, runs)
}

// parseRunLine parses the line of a run that shares the host (see runPrefix). An
// info.json that isn't valid, or was cut off, leaves info nil.
func parseRunLine(line string) (run heldBy, ok bool) {
	line, ok = strings.CutPrefix(line, runPrefix)
	fields := strings.SplitN(line, " ", runFields)
	if !ok || len(fields) < runFields {
		return heldBy{}, false
	}
	run = heldBy{idle: fields[0] == "idle", beat: heartbeatAge(fields[1], fields[2])}
	for _, slot := range strings.Split(fields[3], ",") {
		if n, err := strconv.Atoi(slot); err == nil {
			run.slots = append(run.slots, n)
		}
	}
	slices.Sort(run.slots)
	if info, err := lock.ParseLockInfo([]byte(fields[4])); err == nil {
		run.info = info
	}
	return run, true
}

// isPlaceholder reports whether an info.json stands for all the runs that share
// a host, and not for one run. The lock directory has its "shared" file then too,
// unless the host was being opened or closed just as it was read.
func isPlaceholder(content string) bool {
	var group struct {
		Shared int `json:"shared"`
	}
	return json.Unmarshal([]byte(content), &group) == nil && group.Shared > 0
}

// hasHost reports whether the run still counts as having the host, by the rules
// of lock.IsHeld and lock.Acquire.
func (c *Collector) hasHost(run heldBy) bool {
	stale := staleByDefault
	if c.lockConfig != nil && c.lockConfig.Stale > 0 {
		stale = c.lockConfig.Stale
	}
	if run.info == nil {
		return run.beat != nil && *run.beat <= stale
	}
	if run.idle && run.info.Ended() {
		return false // the next run takes its place at once
	}
	// A long run is still live, so its heartbeat counts. When it started is the
	// fallback for a host that couldn't stat the file.
	age := run.info.Age()
	if run.beat != nil {
		age = *run.beat
	}
	// A job still running on this machine keeps the host.
	return age <= stale || run.info.HasLiveLocalJob()
}

// describe returns what's shown of the run.
func (run heldBy) describe() LockRun {
	if run.info == nil {
		return LockRun{Holder: unknownHolder, Slots: run.slots}
	}
	return LockRun{
		Holder:  run.info.String(),
		Started: run.info.Started,
		Command: run.info.Command,
		Slots:   run.slots,
	}
}

// newHostLockInfo sums up the runs that have a host of this many slots, at least
// one of them. Runs that don't say when they started come last.
func newHostLockInfo(slots int, runs []LockRun) *HostLockInfo {
	slices.SortStableFunc(runs, func(a, b LockRun) int {
		if a.Started.IsZero() != b.Started.IsZero() {
			return b.Started.Compare(a.Started)
		}
		return a.Started.Compare(b.Started)
	})
	used := 0
	for _, run := range runs {
		used += len(run.Slots)
	}
	longest := runs[0]
	return &HostLockInfo{
		IsLocked:  true,
		Holder:    longest.Holder,
		Started:   longest.Started,
		Command:   longest.Command,
		Slots:     max(slots, used),
		SlotsUsed: used,
		Runs:      runs,
	}
}

// cutHeartbeat splits the heartbeat line off the section of a run that has the
// whole host, and returns the age it gives (see heartbeatAge) and the rest.
func cutHeartbeat(section string) (beat *time.Duration, rest string) {
	line, found := strings.CutPrefix(section, heartbeatPrefix)
	if !found {
		return nil, section
	}
	line, rest, _ = strings.Cut(line, "\n")
	touched, now, _ := strings.Cut(strings.TrimSpace(line), " ")
	return heartbeatAge(touched, now), rest
}

// heartbeatAge returns how long ago a run touched its info.json, nil when the
// host couldn't tell. Both times are from the host's clock, so it doesn't matter
// if that differs from this machine's.
func heartbeatAge(touched, now string) *time.Duration {
	touchedAt, touchedErr := strconv.ParseInt(touched, 10, 64)
	nowAt, nowErr := strconv.ParseInt(now, 10, 64)
	if touchedErr != nil || nowErr != nil {
		return nil
	}
	age := time.Duration(nowAt-touchedAt) * time.Second
	return &age
}
