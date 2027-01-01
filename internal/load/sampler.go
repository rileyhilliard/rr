package load

import (
	"context"
	"runtime"
	"sync"
	"time"

	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/pkg/sshutil"
)

// Five seconds leaves room for top to take its two readings and keeps
// short commands from competing with a sample for the first SSH session.
var interval = 5 * time.Second

// SetIntervalForTesting changes the interval for samplers started before
// the returned function runs. Don't change it while starting a sampler.
func SetIntervalForTesting(d time.Duration) func() {
	old := interval
	interval = d
	return func() { interval = old }
}

// Sampler belongs to one connection. Several commands can be sampled at the same
// time: each gets the load of the whole host while it ran. There's never more than
// one request to the host. One can still be waiting for its session after the
// command that made it ended, even when the next subtask starts.
type Sampler struct {
	mu      sync.Mutex
	current *reading // the request under way, nil for none
}

// Start samples one command. Call the returned function once when it ends.
// It joins the ticker, never a host request.
func (s *Sampler) Start(ctx context.Context, conn *host.Connection) func() *Summary {
	if conn.IsLocal || conn.LocalReason != "" || conn.Client == nil {
		return func() *Summary { return nil }
	}
	start := time.Now()
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan *Summary, 1)
	go s.collect(ctx, conn.Client, interval, start, done)
	return func() *Summary {
		cancel()
		return <-done
	}
}

func (s *Sampler) collect(ctx context.Context, client sshutil.SSHClient, every time.Duration, start time.Time, done chan<- *Summary) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	answers := make(chan sample, 1)
	var samples []sample
	gaps := 0
	waiting := false // for the answer to the last tick's request
	take := func(p sample) {
		waiting = false
		if p.cores == 0 {
			gaps++
			return
		}
		samples = append(samples, p)
	}
	for {
		select {
		case <-ctx.Done():
			select {
			case p := <-answers:
				take(p)
			default: // a request that the command's end cut off isn't a gap
			}
			done <- s.finish(client, samples, gaps, start, time.Now())
			return
		case at := <-ticker.C:
			if waiting {
				gaps++
				continue
			}
			r := s.join(ctx, client, every)
			if r == nil {
				gaps++
				continue
			}
			waiting = true
			go s.await(ctx, r, at, every, answers)
		case p := <-answers:
			take(p)
		}
	}
}

// await always answers while the command runs, with an empty sample when the
// reading failed or was late.
func (s *Sampler) await(ctx context.Context, r *reading, at time.Time, limit time.Duration, answers chan<- sample) {
	defer s.leave(r)
	limited, cancel := context.WithDeadline(ctx, at.Add(limit))
	defer cancel()
	var p sample
	select {
	case <-r.done:
		p = r.sample
	case <-limited.Done():
		if ctx.Err() != nil {
			return // cut off by the command's end
		}
	}
	p.at = at
	select {
	case answers <- p:
	case <-ctx.Done():
	}
}

// Only local /proc needs neither a process nor a round trip. A final
// reading with no earlier counters couldn't give a CPU percentage.
func (s *Sampler) finish(client sshutil.SSHClient, samples []sample, gaps int, start, end time.Time) *Summary {
	_, local := client.(*host.LocalClient)
	if !local || runtime.GOOS != "linux" || len(samples) == 0 || s.isReading() {
		return summarize(samples, gaps, start, end)
	}
	p, err := linuxFiles()
	if err != nil || p.cores == 0 {
		return summarize(samples, gaps+1, start, end)
	}
	if p.counters.Total > samples[len(samples)-1].counters.Total {
		p.at = end
		samples = append(samples, p)
	}
	return summarize(samples, gaps, start, end)
}
