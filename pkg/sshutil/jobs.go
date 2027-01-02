package sshutil

import (
	"crypto/rand"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/rileyhilliard/rr/internal/util"
)

// What an rr runs on a host is on record there while it runs, so that another
// rr can tell whether the host is really free, and can stop what a dead or
// sleeping one left behind. The record is a directory (rr's lock directory)
// with these files:
//
//	job.<name>     one for each command: the pid of its login shell and the
//	               host's time when it started, in Unix seconds
//	key.<key>      there for as long as its run may start commands
//	stopped.<pid>  the login shell with this pid was told to stop, or can be
//	               stopped without anyone noting it here (see ExecTTYContext)
//
// A command writes its job file and then looks for the key. Who takes the host
// over removes the key and then reads the job files. So either the command
// finds the key gone and doesn't start, or its job file is found.
//
// The host does all of this in the shell command that runs the job, which costs
// no round trip and leaves no moment in which a command runs unrecorded.

// JobDir is where a client's commands are on record while they run.
type JobDir struct {
	Path string // on the host; a $VARIABLE in it is expanded there
	Key  string // see NewJobKey
	// Refused is what a command returns instead of running once the key is gone.
	Refused error
	// Unrecorded is what a command returns instead of running when the host
	// can't write its job file, on a full disk for example. Nobody could tell
	// then that it runs, and a run that takes the host over would start on top
	// of it.
	Unrecorded error
}

// refusal is the error for a command that was kept from starting, given what
// its shell said: refusedMark or unrecordedMark. It's nil for anything else.
func (d JobDir) refusal(mark string) error {
	switch mark {
	case refusedMark:
		return d.Refused
	case unrecordedMark:
		return d.Unrecorded
	}
	return nil
}

// What a job's start leaves in $why when the command may not run.
const (
	refusedMark    = "refused"    // the key is gone
	unrecordedMark = "unrecorded" // the job file can't be written
)

// NewJobKey returns a key for a JobDir.
func NewJobKey() string { return rand.Text() }

// CreateKey is shell that puts d's key into the directory, which has to exist.
// It fails when that isn't possible.
func (d JobDir) CreateKey() string {
	return fmt.Sprintf("echo > %q", d.Path+"/key."+d.Key)
}

// JobRecorder is a client whose commands can be put on record. It's separate
// from SSHClient because commands on this machine have their own way (see
// host.LocalClient.SetOnStart).
type JobRecorder interface {
	// RecordJobs has every command and program that starts from now on put on
	// record in dir. A zero JobDir ends that.
	RecordJobs(dir JobDir)

	// RecordedProgram is for a program that the caller starts on the host over
	// a connection of its own, like rsync's server. It returns the shell words
	// to run in the program's place. The caller passes what that wrote to
	// stderr to done once it's over; the error is JobDir.Refused or
	// JobDir.Unrecorded if the program was kept from starting. Without a record,
	// program comes back as it is.
	RecordedProgram(program string) (command string, done func(stderr string) error)

	// LeftRunning reports whether a canceled command on record was left to
	// finish its cleanup and still runs. It fails when the host can't be asked.
	LeftRunning() (bool, error)
}

var _ JobRecorder = (*Client)(nil)

// jobRecord is a client's side of the record.
type jobRecord struct {
	mu    sync.Mutex
	dir   JobDir
	ended []string // jobs that are over, whose files are still on the host
	left  bool     // whether a canceled command was left running
}

// RecordJobs implements JobRecorder.
func (c *Client) RecordJobs(dir JobDir) {
	c.jobs.mu.Lock()
	defer c.jobs.mu.Unlock()
	c.jobs.dir, c.jobs.ended, c.jobs.left = dir, nil, false
}

// recordedJob is a job that's about to start. nil means there's no record.
type recordedJob struct {
	record *jobRecord
	dir    JobDir
	name   string
	ended  []string // files of earlier jobs to clean up
}

// newJob returns the job for the next command.
func (r *jobRecord) newJob() *recordedJob {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.dir.Path == "" {
		return nil
	}
	// The files of ended jobs go with the next one's command. A session of
	// their own could cost a running command its watcher (see openSession).
	job := &recordedJob{record: r, dir: r.dir, name: rand.Text(), ended: r.ended}
	r.ended = nil
	return job
}

// path is where jobs are on record, "" for nowhere.
func (r *jobRecord) path() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.dir.Path
}

// over notes that the job's command has ended. Whatever it left in the
// background isn't part of the job.
func (j *recordedJob) over() {
	if j == nil {
		return
	}
	j.record.mu.Lock()
	defer j.record.mu.Unlock()
	if j.record.dir == j.dir {
		j.record.ended = append(j.record.ended, j.name)
	}
}

// leave notes that the job's command was canceled but may run on.
func (j *recordedJob) leave() {
	if j == nil {
		return
	}
	j.record.mu.Lock()
	defer j.record.mu.Unlock()
	if j.record.dir == j.dir {
		j.record.left = true
	}
}

// start is shell that puts the job on record under pid, a shell expression. It
// runs refuse, with the reason in $why, when the key is gone or the job can't be
// written down. It leaves the directory in $jobs, for stop to use, and prints
// nothing itself, since its output would pass for the command's.
func (j *recordedJob) start(pid, refuse string) string {
	if j == nil {
		return "jobs=;"
	}
	var cleanup strings.Builder
	for _, name := range j.ended {
		fmt.Fprintf(&cleanup, ` "$jobs/job.%s"`, name)
	}
	if cleanup.Len() > 0 {
		cleanup.WriteString(" 2>/dev/null;")
	}
	return fmt.Sprintf(`jobs=%q; why=; %s{ echo %s $(date +%%s) > "$jobs/job.%s"; } 2>/dev/null || why=%s; [ -e "$jobs/key.%s" ] || why=%s; [ -z "$why" ] || { rm -f "$jobs/job.%s" 2>/dev/null; %s; };`,
		j.dir.Path, prefixed("rm -f", cleanup.String()), pid, j.name, unrecordedMark, j.dir.Key, refusedMark, j.name, refuse)
}

// prefixed is prefix and text, or nothing without text.
func prefixed(prefix, text string) string {
	if text == "" {
		return ""
	}
	return prefix + text + " "
}

// lacksKey reports whether the host says that d's key is gone.
func (c *Client) lacksKey(d JobDir) bool {
	check := fmt.Sprintf(`[ -e %q ] || echo gone`, d.Path+"/key."+d.Key)
	return strings.TrimSpace(c.execWithin(interruptGrace, check)) == "gone"
}

// cannotRecord reports whether the host says that it can't write in d.
func (c *Client) cannotRecord(d JobDir) bool {
	check := fmt.Sprintf(`f=%q; { echo 1 > "$f"; } 2>/dev/null || echo full; rm -f "$f"`, d.Path+"/probe."+rand.Text())
	return strings.TrimSpace(c.execWithin(interruptGrace, check)) == "full"
}

// RecordedProgram implements JobRecorder.
func (c *Client) RecordedProgram(program string) (command string, done func(stderr string) error) {
	job := c.jobs.newJob()
	if job == nil {
		return program, func(string) error { return nil }
	}
	marker := "rr-job-" + rand.Text() + ":"
	// The exec keeps the pid that's on record.
	script := job.start("$$", fmt.Sprintf(`echo "%s$why" >&2; exit 1`, marker)) + ` exec "$@"`
	return fmt.Sprintf("sh -c %s rr-job %s", util.ShellQuote(script), program), func(stderr string) error {
		job.over()
		_, said, _ := strings.Cut(stderr, marker)
		mark, _, _ := strings.Cut(said, "\n")
		return job.dir.refusal(strings.TrimSpace(mark))
	}
}

// LeftRunning implements JobRecorder.
func (c *Client) LeftRunning() (bool, error) {
	c.jobs.mu.Lock()
	dir, ended, left := c.jobs.dir, slices.Clone(c.jobs.ended), c.jobs.left
	c.jobs.mu.Unlock()
	if !left || dir.Path == "" {
		return false, nil
	}
	var cmd strings.Builder
	for _, name := range ended {
		fmt.Fprintf(&cmd, "rm -f %q; ", dir.Path+"/job."+name)
	}
	cmd.WriteString(CheckJobs(fmt.Sprintf("%q", dir.Path)))
	_, _, exitCode, err := c.Exec(cmd.String())
	return exitCode == JobsRunning, err
}

// Exit codes of CheckJobs and StopJobs. Any other means that no job runs, as
// far as the host can tell.
const (
	JobsRunning = 75 // some job is still running
	JobsStopped = 76 // some were, and StopJobs stopped them all
)

// CheckJobs is a shell command that exits with JobsRunning if any job on record
// in dir, a shell word, is running.
func CheckJobs(dir string) string { return jobsCommand(checkScript, dir) }

// StopJobs is a shell command that stops the jobs on record in dir, a shell
// word, and what runs under them: SIGTERM, and SIGKILL 3 seconds later. No new
// ones can start from then on. It exits with JobsStopped if there were any, and
// with JobsRunning if one is still there, in which case jobs can start again.
//
// Where ps can't say how old a process is, it can't tell a job from a process
// that got the job's pid later. Then it stops nothing.
func StopJobs(dir string) string { return jobsCommand(stopScript, dir) }

func jobsCommand(script, dir string) string {
	return fmt.Sprintf("sh -c %s rr-jobs %s %s %s %s", util.ShellQuote(oneLine(script)),
		util.ShellQuote(oneLine(watchedTargets)), util.ShellQuote(oneLine(leaderlessGroup)), util.ShellQuote(oneLine(notZombie)),
		dir)
}

// targetsFunction defines targets, which prints what to signal to stop the
// running jobs, as watchedTargets does, or "unsure". A login shell that's gone
// has finished its command, and what that left in the background stays. That
// isn't so for a shell that was told to stop: what's left in its group then is a
// part of the command that didn't obey.
const targetsFunction = `
exec 2>/dev/null;
pick=$1; leaderless=$2; living=$3; jobs=$4;
targets() {
	now=$(date +%s);
	list=$(ps -A -o ppid= -o pid= -o pgid= -o etime= -o stat= | awk "$living");
	for job in "$jobs"/job.*; do
		read -r pid since rest < "$job" || continue;
		[ "$pid" -gt 1 ] && [ "$since" -gt 0 ] || continue;
		if [ "$list" ]; then
			echo "$list" | awk -v running="$pid" -v silent=$((now - since)) "$pick";
			[ -e "$jobs/stopped.$pid" ] && echo "$list" | awk -v leader="$pid" "$leaderless";
		elif kill -0 "$pid"; then
			echo unsure;
		fi;
	done;
};`

// checkScript is what CheckJobs runs.
var checkScript = targetsFunction + fmt.Sprintf(`
[ "$(targets)" ] && exit %d;
exit 0`, JobsRunning)

// stopScript is what StopJobs runs.
var stopScript = targetsFunction + fmt.Sprintf(`
key=;
for file in "$jobs"/key.*; do [ -e "$file" ] && key=$file && rm -f "$file"; done;
running=$(targets);
[ "$running" ] || exit 0;
case $running in *unsure*) exit 0;; esac;
for job in "$jobs"/job.*; do
	read -r pid rest < "$job" && kill -0 "$pid" && echo > "$jobs/stopped.$pid";
done;
for target in $running; do kill -TERM $target; done;
for second in 1 2 3; do
	sleep 1;
	left=;
	for target in $running; do kill -0 $target && left=1; done;
	[ "$left" ] || break;
done;
for try in 1 2 3; do
	running="$running $(targets)";
	for target in $running; do kill -KILL $target; done;
	running=$(targets);
	[ "$running" ] || exit %[2]d;
	sleep 1;
done;
[ "$key" ] && echo > "$key";
exit %[1]d`, JobsRunning, JobsStopped)

// notZombie is the awk program that drops processes that are over but still
// listed, from ps's list with the state in the fifth column. Nothing can stop
// those, and in a container without an init they can stay forever.
const notZombie = `index($5, "Z") == 1 { next } { print }`

// leaderlessGroup is the awk program that prints the process group that leader
// led, as -pgid, if processes are left in it but leader isn't one of them.
const leaderlessGroup = `
$2 == leader { led = 1 }
$3 == leader { left = 1 }
END { if (left && led == 0) print "-" leader }`
