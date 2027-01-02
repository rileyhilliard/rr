package script

import (
	"encoding/hex"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rileyhilliard/rr/pkg/sshutil"
)

// State is what ReadState and ReleaseLock print. The contents of files are as they are
// on the host, nil for one that can't be read.
type State struct {
	Dir string // the asking run's directory, resolved

	Whole    *Whole // the run that has the whole host, nil without one
	Shared   bool   // runs share the host
	Capacity int    // of a shared host; 0, which nobody shares at, when the file is broken
	Runs     []SharedRun

	Tickets []Ticket // those that haven't expired, in the order of their names
}

// Whole is a run that has the whole host.
type Whole struct {
	Info []byte
	Age  time.Duration // since its last sign of life; negative when unknown
}

// SharedRun is a run on a shared host.
type SharedRun struct {
	Key     string // its directory's name
	Dir     string // where it works
	Info    []byte
	Age     time.Duration // since its last sign of life; negative when unknown
	Slots   []int         // lowest first
	Retired bool          // another run is taking it over
}

// ParseState reads a State. A login shell's startup files can print things too, so
// it calls skipped with each line it doesn't know.
func ParseState(stdout []byte, skipped func(line string)) State {
	var state State
	for line := range strings.Lines(string(stdout)) {
		about, rest, _ := strings.Cut(strings.TrimSuffix(line, "\n"), " ")
		switch about {
		case "dir":
			state.Dir = string(unhex(rest))
		case "whole":
			age, info, _ := strings.Cut(rest, " i")
			state.Whole = &Whole{Info: unhex(info), Age: parseAge(age)}
		case "shared":
			state.Whole, state.Shared = nil, true
			state.Capacity, _ = strconv.Atoi(rest)
		case "run":
			if run, ok := parseRun(rest); ok {
				state.Runs = append(state.Runs, run)
			} else {
				skipped(line)
			}
		case "free":
			state.Whole, state.Shared, state.Capacity, state.Runs = nil, false, 0, nil
		case "ticket":
			content, name, _ := strings.Cut(strings.TrimPrefix(rest, "i"), " ")
			state.Tickets = append(state.Tickets, Ticket{Name: name, Content: string(unhex(content))})
		default:
			skipped(line)
		}
	}
	slices.SortFunc(state.Tickets, func(a, b Ticket) int { return strings.Compare(a.Name, b.Name) })
	return state
}

// parseRun reads the rest of a line about a run.
func parseRun(text string) (SharedRun, bool) {
	fields := strings.SplitN(text, " ", 6)
	if len(fields) != 6 {
		return SharedRun{}, false
	}
	run := SharedRun{
		Key:     fields[5],
		Dir:     strings.TrimSuffix(string(unhex(strings.TrimPrefix(fields[3], "d"))), "\n"),
		Info:    unhex(strings.TrimPrefix(fields[4], "i")),
		Age:     parseAge(fields[0]),
		Retired: fields[1] == "r1",
	}
	for number := range strings.SplitSeq(strings.TrimPrefix(fields[2], "s"), ",") {
		if slot, err := strconv.Atoi(number); err == nil {
			run.Slots = append(run.Slots, slot)
		}
	}
	slices.Sort(run.Slots)
	return run, true
}

// parseAge reads an age in seconds. It's negative when unknown.
func parseAge(text string) time.Duration {
	seconds, err := strconv.Atoi(text)
	if err != nil {
		return -1
	}
	return time.Duration(seconds) * time.Second
}

// unhex is what text stands for, nil for an empty text: that's how a file that can't be
// read comes back.
func unhex(text string) []byte {
	content, err := hex.DecodeString(text)
	if err != nil || len(content) == 0 {
		return nil
	}
	return content
}

// jobsPrefix starts FindJobs's line about a directory, before the exit code of
// sshutil.CheckJobs.
const jobsPrefix = "jobs "

// ParseJobs reads from FindJobs's output which of these directories have no job
// running. One that the host says nothing about isn't among them.
func ParseJobs(stdout []byte, dirs []string) (idle []string) {
	next := 0
	for line := range strings.Lines(string(stdout)) {
		code, ok := strings.CutPrefix(strings.TrimSpace(line), jobsPrefix)
		if !ok || next == len(dirs) {
			continue
		}
		if code != fmt.Sprint(sshutil.JobsRunning) {
			idle = append(idle, dirs[next])
		}
		next++
	}
	return idle
}

// LastLine is the last line a command printed. A login shell's startup files can print
// things before it.
func LastLine(stdout []byte) string {
	text := strings.TrimSpace(string(stdout))
	return text[strings.LastIndexByte(text, '\n')+1:]
}

// mutexHeldPrefix starts the line on stderr with which a command says who kept the mutex
// from it: the pid and then the guard's path (see mutex_say_held in mutex.sh).
const mutexHeldPrefix = "rr-mutex-held "

// ReadMutexHolder reads from what a command said on stderr who kept the mutex from it:
// the process on the host, 0 when unknown, and the file that names it. ok is false when
// it says nothing about that.
func ReadMutexHolder(stderr []byte) (pid int, guard string, ok bool) {
	for line := range strings.Lines(string(stderr)) {
		if said, found := strings.CutPrefix(strings.TrimRight(line, "\r\n"), mutexHeldPrefix); found {
			number, guard, _ := strings.Cut(said, " ")
			pid, _ = strconv.Atoi(number)
			return pid, guard, true
		}
	}
	return 0, "", false
}
