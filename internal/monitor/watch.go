package monitor

import (
	"context"
	"slices"
	"sync"
	"time"
)

// WatchSample identifies the host even when its snapshot is still in flight.
type WatchSample struct {
	HostResult
	Late bool
}

// Watch emits one reading per interval and a final reading at the duration
// limit if it falls between ticks. Both durations must be positive.
func (c *Collector) Watch(ctx context.Context, interval, duration time.Duration, emit func(time.Time, []WatchSample) error) error {
	var workers sync.WaitGroup
	ctx, cancel := context.WithCancel(ctx)
	defer workers.Wait()
	defer cancel()

	aliases := c.Hosts()
	slices.Sort(aliases)
	pending := make([]chan HostResult, len(aliases))
	start := time.Now()
	for elapsed := time.Duration(0); elapsed < duration; {
		for i, alias := range aliases {
			if pending[i] != nil {
				continue
			}
			ready := make(chan HostResult, 1)
			pending[i] = ready
			workers.Go(func() { ready <- c.snapshotOne(ctx, alias) })
		}

		// Anchor each deadline to the start so writing a line adds no drift.
		elapsed += min(interval, duration-elapsed)
		due := start.Add(elapsed)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Until(due)):
			if err := emit(due, takeSamples(aliases, pending)); err != nil {
				return err
			}
		}
	}
	return nil
}

// takeSamples frees a host for another snapshot only after its previous
// result has gone into a reading. A late host keeps its original deadline.
func takeSamples(aliases []string, pending []chan HostResult) []WatchSample {
	samples := make([]WatchSample, len(aliases))
	for i, alias := range aliases {
		select {
		case samples[i].HostResult = <-pending[i]:
			pending[i] = nil
		default:
			samples[i] = WatchSample{HostResult: HostResult{Alias: alias}, Late: true}
		}
	}
	return samples
}
