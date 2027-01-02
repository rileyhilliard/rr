package doctor

// Checks that the slots configured for hosts can take effect.

import (
	"fmt"
	"sort"
	"strings"

	"github.com/rileyhilliard/rr/internal/config"
)

// SlotsCheck reports which hosts several runs can use at once, and warns when
// locking is off: slots are places in the lock, so nothing hands them out then.
type SlotsCheck struct {
	Hosts map[string]config.Host // those in scope, whatever their slots
	Lock  config.LockConfig
}

func (c *SlotsCheck) Name() string     { return "host_slots" }
func (c *SlotsCheck) Category() string { return "CONFIG" }

func (c *SlotsCheck) Run() CheckResult {
	names := hostsWithSlots(c.Hosts)
	slots := make([]string, len(names))
	for i, name := range names {
		slots[i] = fmt.Sprintf("%s has slots: %d", name, c.Hosts[name].SlotCount())
	}
	message := strings.Join(slots, ", ")

	if !c.Lock.Enabled {
		return CheckResult{
			Name:       c.Name(),
			Status:     StatusWarn,
			Message:    message + ", but lock.enabled: false turns slots off",
			Suggestion: "Without the lock, any number of runs start at once and each gets RR_SLOT=0. Set lock.enabled: true in .rr.yaml, or remove slots from ~/.rr/config.yaml.",
		}
	}
	return CheckResult{
		Name:    c.Name(),
		Status:  StatusPass,
		Message: message,
	}
}

func (c *SlotsCheck) Fix() error {
	return nil
}

// NewSlotsChecks creates the check for slots, when a host has more than one.
func NewSlotsChecks(hosts map[string]config.Host, lock config.LockConfig) []Check {
	if len(hostsWithSlots(hosts)) == 0 {
		return nil
	}
	return []Check{&SlotsCheck{Hosts: hosts, Lock: lock}}
}

// hostsWithSlots returns the names of the hosts that several runs can use at
// once, sorted.
func hostsWithSlots(hosts map[string]config.Host) []string {
	var names []string
	for name := range hosts {
		if hosts[name].SlotCount() > 1 {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}
