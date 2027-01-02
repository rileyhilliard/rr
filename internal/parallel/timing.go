package parallel

import (
	"slices"
	"time"

	"github.com/rileyhilliard/rr/internal/load"
)

// PhaseDurations accumulates the time one host spent in each phase, before
// rounding for output. Exec is the time in which any subtask ran there, so
// subtasks side by side don't add up to more than went by.
type PhaseDurations struct {
	Connect, Queue, Sync, Setup, Exec time.Duration
}

// AddLock splits acquisition at the first notice that the lock was held.
// Taking a free lock is part of connecting.
func (d *PhaseDurations) AddLock(start, waiting time.Time) {
	end := time.Now()
	if !waiting.IsZero() {
		d.Queue += end.Sub(waiting)
		end = waiting
	}
	d.Connect += end.Sub(start)
}

// PhaseTiming describes a single run or one host of a parallel run.
type PhaseTiming struct {
	Connect float64 `json:"connect_s"`
	Queue   float64 `json:"queue_s"`
	Sync    float64 `json:"sync_s"`
	Setup   float64 `json:"setup_s"`
	Exec    float64 `json:"exec_s"`
}

func (d PhaseDurations) Seconds() PhaseTiming {
	return PhaseTiming{
		Connect: seconds(d.Connect),
		Queue:   seconds(d.Queue),
		Sync:    seconds(d.Sync),
		Setup:   seconds(d.Setup),
		Exec:    seconds(d.Exec),
	}
}

// seconds rounds to milliseconds without the float noise Duration.Seconds adds,
// so 2.764s prints as 2.764.
func seconds(d time.Duration) float64 {
	return float64(d.Round(time.Millisecond).Milliseconds()) / 1000
}

// Timing sums command time across subtasks. Hosts overlap, so exec_s can
// exceed the result's duration_s, the elapsed time of the invocation.
type Timing struct {
	Hosts map[string]PhaseTiming `json:"hosts"`
	Tasks []TaskTiming           `json:"tasks"`
	Exec  float64                `json:"exec_s"`
}

// TaskTiming has a start offset only if the command ran, even when it was zero.
type TaskTiming struct {
	Task  string        `json:"task"`
	Host  string        `json:"host"`
	Start *float64      `json:"start_s,omitempty"`
	Exec  float64       `json:"exec_s"`
	Load  *load.Summary `json:"load,omitempty"`
	// Slot and Slots are the slot it ran in, on a host that has several.
	Slot  *int `json:"slot,omitempty"`
	Slots int  `json:"slots,omitempty"`
	// Estimate is what the scheduler expected of the task on this host, from
	// earlier runs. It's nil when it didn't know.
	Estimate *TaskEstimate `json:"estimate,omitempty"`
}

// TaskEstimate is a HostEstimate for output. Source says whether it comes from
// runs on the host ("host") or from the task's runs on any ("task").
type TaskEstimate struct {
	Exec    float64 `json:"exec_s"`
	Source  string  `json:"source"`
	Samples int     `json:"samples"`
}

func newTaskEstimate(estimate HostEstimate) *TaskEstimate {
	if estimate.Duration <= 0 {
		return nil
	}
	source := "task"
	if estimate.Samples > 0 {
		source = "host"
	}
	return &TaskEstimate{Exec: seconds(estimate.Duration), Source: source, Samples: estimate.Samples}
}

// timing walks the plan in order. Results arrive in completion order and
// fail-fast can leave a task without one.
func (o *Orchestrator) timing(start time.Time) Timing {
	byTask := make(map[string]*TaskResult, len(o.results))
	for i := range o.results {
		r := &o.results[i]
		byTask[r.ID()] = r
	}
	timing := Timing{Hosts: make(map[string]PhaseTiming), Tasks: make([]TaskTiming, len(o.tasks))}
	var total time.Duration
	for i := range o.tasks {
		task := &o.tasks[i]
		entry := &timing.Tasks[i]
		entry.Task, entry.Host = task.Name, NoHost
		r := byTask[task.ID()]
		if r == nil {
			continue
		}
		entry.Host = r.Host
		if !r.Ran {
			continue
		}
		offset := seconds(r.StartTime.Sub(start))
		// Sum the displayed durations so the totals agree with the subtasks.
		elapsed := r.Duration.Round(time.Millisecond)
		entry.Load = r.Load
		entry.Estimate = newTaskEstimate(task.EstimateOn(r.Host))
		entry.Start, entry.Exec = &offset, seconds(elapsed)
		total += elapsed
		if slot, ok := r.SlotToReport(); ok {
			entry.Slot, entry.Slots = &slot.Index, slot.Count
		}
	}
	for name, busy := range busyTimes(o.results) {
		onHost := o.durations[name]
		onHost.Exec = busy
		o.durations[name] = onHost
	}
	for name, d := range o.durations {
		timing.Hosts[name] = d.Seconds()
	}
	timing.Exec = seconds(total)
	return timing
}

// busyTimes is how long each host ran at least one subtask's command. Time in
// which several ran counts once.
func busyTimes(results []TaskResult) map[string]time.Duration {
	ran := make([]*TaskResult, 0, len(results))
	for i := range results {
		if results[i].Ran {
			ran = append(ran, &results[i])
		}
	}
	slices.SortStableFunc(ran, func(a, b *TaskResult) int { return a.StartTime.Compare(b.StartTime) })

	busy := make(map[string]time.Duration)
	coveredUntil := make(map[string]time.Time)
	for _, r := range ran {
		until := coveredUntil[r.Host]
		switch {
		case !r.StartTime.Before(until):
			busy[r.Host] += r.Duration.Round(time.Millisecond) // as shown, so the totals agree
		case r.EndTime.After(until):
			busy[r.Host] += r.EndTime.Sub(until).Round(time.Millisecond)
		default:
			continue
		}
		coveredUntil[r.Host] = r.EndTime
	}
	return busy
}
