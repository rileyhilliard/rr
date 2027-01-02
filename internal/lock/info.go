package lock

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"time"
)

// LockInfo contains metadata about who holds a lock.
type LockInfo struct {
	User         string    `json:"user"`
	Hostname     string    `json:"hostname"`
	Started      time.Time `json:"started"`
	PID          int       `json:"pid"`
	Command      string    `json:"command,omitempty"`
	MachineToken string    `json:"machine_token,omitempty"`
	// Dir is the directory the holder's run works in on the host. Empty in a
	// lock written before this field existed.
	Dir string `json:"dir,omitempty"`
	// Jobs are the jobs a local host is running under this lock, each recorded
	// once it has started (see Lock.SetJobPGID). A job runs in its own session,
	// so it outlives a killed rr; while one of their groups exists the holder
	// counts as alive. Empty for a remote host, and in a lock written before
	// this field existed, which has only JobPGID.
	Jobs []LocalJob `json:"jobs,omitempty"`
	// JobPGID is the process group of the job that started last. An rr that
	// doesn't know Jobs goes by this one. 0 when unknown (a remote host, or a
	// lock written before this field existed).
	JobPGID int `json:"job_pgid,omitempty"`
	// JobStarted is when the job in JobPGID started (see LocalJob.Started).
	// Zero in a lock written before this field existed, where any group with
	// that id counts as the job.
	JobStarted time.Time `json:"job_started,omitzero"`
	// Stopping is set by a run that has ended while a command it canceled was
	// still cleaning up on the host. The lock is there for that command only.
	Stopping bool `json:"stopping,omitempty"`
}

// LocalJob is a command running on this machine under a lock.
type LocalJob struct {
	PGID int `json:"pgid"` // its process group
	// Started is when the job started. Once it and rr are gone, a later process
	// can get the job's pid and lead a group with the same id; its start time
	// tells it apart (see jobGroupAlive).
	Started time.Time `json:"started,omitzero"`
}

// NewLockInfo creates a LockInfo with the current user, hostname, time, PID, and command.
func NewLockInfo(command string) (*LockInfo, error) {
	hostname, err := os.Hostname()
	if err != nil {
		hostname = "unknown"
	}

	return &LockInfo{
		User:         currentUser(),
		Hostname:     hostname,
		Started:      time.Now(),
		PID:          os.Getpid(),
		Command:      command,
		MachineToken: machineToken(),
	}, nil
}

func currentUser() string {
	user := os.Getenv("USER")
	if user == "" {
		user = "unknown"
	}
	return user
}

// Age returns how long ago the lock was acquired.
func (i *LockInfo) Age() time.Duration {
	return time.Since(i.Started)
}

// SameMachine reports whether the lock was acquired from this machine.
// Machine tokens are compared when both sides have one; otherwise it falls
// back to matching hostname AND user, since default hostnames (e.g.
// "MacBook-Pro.local") collide across machines.
func (i *LockInfo) SameMachine() bool {
	if i.MachineToken != "" {
		if tok := machineToken(); tok != "" {
			return i.MachineToken == tok
		}
	}
	hostname, err := os.Hostname()
	if err != nil {
		return false
	}
	return i.Hostname == hostname && i.User == currentUser()
}

// IsDeadLocalHolder reports whether the lock is held by a process on this
// machine that is no longer running, and whose jobs (when recorded) have
// stopped too. Such locks are safe to remove immediately instead of waiting
// for the staleness threshold. A SIGKILLed rr leaves its local jobs running in
// their own sessions; the lock stays held until the last one is gone. A group
// that now has a job's id but started after it isn't the job (see
// jobGroupAlive).
func (i *LockInfo) IsDeadLocalHolder() bool {
	if i.PID <= 0 || i.PID == os.Getpid() {
		return false
	}
	if !i.SameMachine() {
		return false
	}
	if processAlive(i.PID) {
		return false
	}
	return !i.jobRuns()
}

// jobRuns reports whether a job recorded in the lock still runs on this machine.
func (i *LockInfo) jobRuns() bool {
	jobs := i.Jobs
	if len(jobs) == 0 {
		jobs = []LocalJob{{PGID: i.JobPGID, Started: i.JobStarted}}
	}
	return slices.ContainsFunc(jobs, func(job LocalJob) bool {
		return job.PGID > 0 && jobGroupAlive(job.PGID, job.Started)
	})
}

// Ended reports whether the run that took the lock is known to be over, so the
// lock only matters while a command it left on the host still runs.
func (i *LockInfo) Ended() bool {
	return i.Stopping || i.IsDeadLocalHolder()
}

// HasLiveLocalJob reports whether the lock's holder is on this machine and
// a job it recorded is still running. Such a lock is in use however old its
// heartbeat is: a SIGKILLed rr stops touching info.json, but its jobs run on in
// the checkout.
func (i *LockInfo) HasLiveLocalJob() bool {
	return i.SameMachine() && i.jobRuns()
}

// ShortCommand shows the first nonblank line in a holder message.
// Keep a prefix even when the first word alone exceeds the limit.
func ShortCommand(command string) string {
	const limit = 60
	line, _, _ := strings.Cut(strings.TrimSpace(command), "\n")
	line = strings.Join(strings.Fields(line), " ")
	chars := []rune(line)
	if len(chars) <= limit {
		return line
	}
	prefix := string(chars[:limit])
	if chars[limit] != ' ' {
		if space := strings.LastIndexByte(prefix, ' '); space > 0 {
			prefix = prefix[:space]
		}
	}
	return prefix + "..."
}

// Describe returns a human-readable description with command, holder, age,
// and whether the holder is on this machine.
func (i *LockInfo) Describe() string {
	desc := ""
	if command := ShortCommand(i.Command); command != "" {
		desc = "'" + command + "' held by "
	}
	desc += i.User + "@" + i.Hostname + " (pid " + itoa(i.PID)
	if !i.Started.IsZero() {
		desc += ", started " + i.Age().Truncate(time.Second).String() + " ago"
	}
	if i.SameMachine() {
		desc += ", this machine"
	}
	if i.Stopping {
		desc += ", stopped but still shutting down"
	}
	return desc + ")"
}

// Marshal serializes the LockInfo to JSON.
func (i *LockInfo) Marshal() ([]byte, error) {
	return json.Marshal(i)
}

// ParseLockInfo deserializes JSON data into a LockInfo.
func ParseLockInfo(data []byte) (*LockInfo, error) {
	var info LockInfo
	if err := json.Unmarshal(data, &info); err != nil {
		return nil, err
	}
	return &info, nil
}

// String returns a human-readable description of who holds the lock.
func (i *LockInfo) String() string {
	return i.User + "@" + i.Hostname + " (pid " + itoa(i.PID) + ")"
}

// itoa is a simple int-to-string without importing strconv.
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	if n < 0 {
		return "-" + itoa(-n)
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
