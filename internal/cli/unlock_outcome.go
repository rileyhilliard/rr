package cli

// What rr unlock reports for each host, as JSON and with --pretty.

import (
	"fmt"
	"io"

	"github.com/rileyhilliard/rr/internal/lock"
	"github.com/rileyhilliard/rr/internal/ui"
)

// unknownUnlockHolder stands in for a run that doesn't say whose it is.
const unknownUnlockHolder = "unknown"

// hostUnlockOutcome records the result of unlocking a single host.
type hostUnlockOutcome struct {
	Host     string        `json:"host"`
	Status   string        `json:"status"`             // released | not_locked | failed
	Holder   string        `json:"holder,omitempty"`   // the longest-running of Released
	Released []releasedRun `json:"released,omitempty"` // longest-running first
	// SlotsInUse is set when the host has a lock, but no run has the slot that
	// was asked for.
	SlotsInUse *[]int `json:"held_slots,omitempty"`
	Error      string `json:"error,omitempty"`

	failure string // error code of a failed unlock
	slot    *int   // the one slot to release, nil for all
}

// releasedRun is a run that lost the host to rr unlock. One that doesn't say
// whose it is has only its slots.
type releasedRun struct {
	User     string `json:"user,omitempty"`
	Hostname string `json:"hostname,omitempty"`
	Command  string `json:"command,omitempty"`
	Dir      string `json:"dir,omitempty"`
	Slots    []int  `json:"held_slots"`

	description string // as in "'rr test' held by sam@desk (pid 41)"
}

// recordReleased puts the released runs in the outcome.
func (o *hostUnlockOutcome) recordReleased(holders []lock.Holding) {
	for _, h := range holders {
		run := releasedRun{Slots: h.SlotNumbers(), description: unknownUnlockHolder}
		if h.Info != nil {
			run.User, run.Hostname, run.Command, run.Dir = h.Info.User, h.Info.Hostname, h.Info.Command, h.Info.Dir
			run.description = h.Info.Describe()
		}
		o.Released = append(o.Released, run)
	}
	o.Holder = o.Released[0].description
}

// writeUnlockOutcome renders one host's unlock result in pretty mode.
func writeUnlockOutcome(w io.Writer, o *hostUnlockOutcome) {
	switch {
	case o.Status == "released" && len(o.Released) > 1:
		fmt.Fprintf(w, "%s %s: lock released for %d runs:\n", ui.SymbolSuccess, o.Host, len(o.Released))
		for i := range o.Released {
			fmt.Fprintf(w, "    %s: %s\n", slotNames(o.Released[i].Slots), o.Released[i].description)
		}
	case o.Status == "released":
		what := "lock"
		if o.slot != nil {
			what = slotNames(o.Released[0].Slots)
		}
		wasHeldBy := ""
		if o.Holder != unknownUnlockHolder {
			wasHeldBy = fmt.Sprintf(" (was held by %s)", o.Holder)
		}
		fmt.Fprintf(w, "%s %s: %s released%s\n", ui.SymbolSuccess, o.Host, what, wasHeldBy)
	case o.SlotsInUse != nil:
		inUse := "no slot is in use"
		if len(*o.SlotsInUse) > 0 {
			inUse = "in use: " + joinNumbers(*o.SlotsInUse)
		}
		fmt.Fprintf(w, "%s %s: no run has slot %d (%s)\n", ui.SymbolPending, o.Host, *o.slot, inUse)
	case o.Status == "not_locked":
		fmt.Fprintf(w, "%s %s: no lock held\n", ui.SymbolPending, o.Host)
	default:
		fmt.Fprintf(w, "%s %s: %s\n", ui.SymbolFail, o.Host, o.Error)
	}
}
