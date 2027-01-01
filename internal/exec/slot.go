package exec

import (
	"fmt"
	"maps"
	"os"
)

// Slot names one of a host's slots for the command that runs in it.
type Slot struct {
	Index int // from 0; no other run or subtask on the host has it at the same time
	Count int // how many there are while it runs; 1 when it has the whole host
}

// The variables a command reads its slot from.
const (
	SlotVar  = "RR_SLOT"
	SlotsVar = "RR_SLOTS"
)

// Export is cmd, a complete shell command, with the slot's variables exported in
// front of everything in it, setup commands included. The zero Slot is a run
// that nothing coordinates: slot 0 of 1.
func (s Slot) Export(cmd string) string {
	return fmt.Sprintf("export %s=%d; export %s=%d; %s", SlotVar, s.Index, SlotsVar, max(s.Count, 1), cmd)
}

// environ is this process's environment with the slot's variables set. It's for a
// bare local command, which has to stay as the user wrote it: with exports in
// front, some shells start a single command as a child instead of becoming it,
// and a stop signal sent to the shell then doesn't reach the command.
func (s Slot) environ() []string {
	return append(os.Environ(),
		fmt.Sprintf("%s=%d", SlotVar, s.Index), fmt.Sprintf("%s=%d", SlotsVar, max(s.Count, 1)))
}

// Env is env without the slot's variables, so that what Export sets is what the
// command sees. env isn't changed.
func (s Slot) Env(env map[string]string) map[string]string {
	own := maps.Clone(env)
	delete(own, SlotVar)
	delete(own, SlotsVar)
	return own
}
