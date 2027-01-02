package cli

// The slot of its host that a single run has: what its commands see of it, and
// what the events and the result say about it.

import (
	"time"

	"github.com/rileyhilliard/rr/internal/exec"
)

// slot is the slot the run's commands read from their environment. A run
// without a lock has slot 0 of 1.
func (w *WorkflowContext) slot() exec.Slot {
	index, count := w.Lock.Slot()
	return exec.Slot{Index: index, Count: count}
}

// slotDetails is the run's slot as event details, or nil on a host that takes
// one run at a time, where it says nothing.
func (w *WorkflowContext) slotDetails() map[string]interface{} {
	if w.Conn.Host.SlotCount() <= 1 && !w.Lock.Shared() {
		return nil
	}
	slot := w.slot()
	return map[string]interface{}{"slot": slot.Index, "slots": slot.Count}
}

// addSlotDetails records the run's slot for its result.
func (w *WorkflowContext) addSlotDetails() {
	for key, value := range w.slotDetails() {
		w.AddResultDetail(key, value)
	}
}

// lockCompleteEvent emits the lock/complete event.
func lockCompleteEvent(hostName string, duration time.Duration, details map[string]interface{}) {
	WritePhaseEvent(PhaseEvent{
		Type:     "phase",
		Phase:    "lock",
		Status:   "complete",
		Host:     hostName,
		Duration: duration.Seconds(),
		Details:  details,
	})
}
