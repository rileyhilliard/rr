// Package load measures host CPU and memory while a run's command executes.
package load

import (
	"math"
	"time"

	"github.com/rileyhilliard/rr/internal/monitor"
)

// Summary reports percentages for the whole machine, across all cores.
type Summary struct {
	Cores   int      `json:"cores"`
	CPUAvg  float64  `json:"cpu_avg_pct"`
	CPUPeak float64  `json:"cpu_peak_pct"`
	CPULast *float64 `json:"cpu_last_20s_pct,omitempty"`
	MemPeak float64  `json:"mem_peak_pct"`
	Samples int      `json:"samples"`
	Gaps    int      `json:"gaps,omitempty"`
}

type sample struct {
	at       time.Time
	cores    int
	counters monitor.CPUJiffies // Linux
	cpu      float64            // macOS top measures its own interval
	mem      float64
}

// The last 20 seconds show when a shard ends on one core. Allow at least
// one earlier interval so there's something to compare the tail with.
const (
	tail   = 20 * time.Second
	minRun = 25 * time.Second
)

func summarize(samples []sample, gaps int, start, end time.Time) *Summary {
	if len(samples) < 2 {
		return nil
	}
	s := &Summary{Cores: samples[0].cores, Samples: len(samples), Gaps: gaps}
	var all, last average
	for i, p := range samples {
		s.MemPeak = max(s.MemPeak, p.mem)
		pct, weight := p.cpu, 1.0
		if p.counters.Total != 0 {
			if i == 0 {
				continue // the first counters are the baseline
			}
			prev := samples[i-1].counters
			pct = p.counters.BusyPercent(prev)
			weight = float64(p.counters.Total - prev.Total)
		}
		s.CPUPeak = max(s.CPUPeak, pct)
		all.add(pct, weight)
		if p.at.After(end.Add(-tail)) {
			last.add(pct, weight)
		}
	}
	s.CPUAvg = all.percent()
	s.CPUPeak = round(s.CPUPeak)
	s.MemPeak = round(s.MemPeak)
	if end.Sub(start) >= minRun && last.weight > 0 {
		s.CPULast = new(last.percent())
	}
	return s
}

// Longer gaps between Linux readings span more CPU time. Each top reading
// covers one second, regardless of how long it took to get the next one.
type average struct {
	sum, weight float64
}

func (a *average) add(pct, weight float64) {
	a.sum += pct * weight
	a.weight += weight
}

func (a average) percent() float64 {
	if a.weight == 0 {
		return 0
	}
	return round(a.sum / a.weight)
}

func round(pct float64) float64 { return math.Round(pct*10) / 10 }
