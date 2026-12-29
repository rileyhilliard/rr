package cli

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/monitor"
)

const (
	defaultWatchInterval = 5 * time.Second
	minWatchInterval     = 2 * time.Second
)

func monitorWatchCommand(ctx context.Context, hostsFilter string, intervalSet bool) error {
	interval := defaultWatchInterval
	if intervalSet {
		parsed, err := time.ParseDuration(monitorIntervalFlag)
		if err != nil {
			return errors.WrapWithCode(err, errors.ErrConfig,
				fmt.Sprintf("Invalid --interval %q", monitorIntervalFlag), "Try --interval 5s.")
		}
		if parsed < minWatchInterval {
			return errors.New(errors.ErrConfig, "The watch interval is too short to sample CPU",
				"Set --interval to 2s or longer.")
		}
		interval = parsed
	}
	duration, err := time.ParseDuration(monitorForFlag)
	if err != nil || duration <= 0 {
		return errors.WrapWithCode(err, errors.ErrConfig,
			fmt.Sprintf("--for needs a positive duration, got %q", monitorForFlag), "Try --for 10m.")
	}
	scope, err := resolveMonitorScope(hostsFilter)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	collector := scope.newCollector()
	defer collector.Close()
	collector.SetTimeout(scope.timeout)
	return writeWatch(ctx, os.Stdout, collector, interval, duration)
}

type watchEnd struct {
	Type     string     `json:"type"`
	Reason   string     `json:"reason"`
	Readings int        `json:"readings"`
	Error    *JSONError `json:"error,omitempty"`
}

func writeWatch(ctx context.Context, w io.Writer, c *monitor.Collector, interval, duration time.Duration) error {
	enc := json.NewEncoder(w)
	end := watchEnd{Type: "end", Reason: "time_up"}
	answered := false
	causes := make([]error, len(c.Hosts()))
	err := c.Watch(ctx, interval, duration, func(due time.Time, samples []monitor.WatchSample) error {
		for i, sample := range samples {
			if sample.Late {
				continue
			}
			causes[i] = sample.Error
			if sample.Error == nil && sample.Metrics != nil {
				answered = true
			}
		}
		end.Readings++
		return enc.Encode(watchReading(due, samples))
	})

	var failure error
	switch {
	case stderrors.Is(err, context.Canceled):
		end.Reason = "stopped"
		failure = stderrors.Join(errors.NewExitError(130), err)
	case err != nil:
		return watchWriteError(err)
	case !answered:
		end.Reason = "no_hosts"
		problem := errors.WrapWithCode(stderrors.Join(causes...), errors.ErrSSH,
			"No host returned metrics during the watch",
			"Run 'rr doctor' to check the hosts or increase --for if they're still sampling.")
		end.Error = ErrorToJSON(problem)
		failure = stderrors.Join(errors.NewExitError(1), problem)
	}
	if err := enc.Encode(end); err != nil {
		return watchWriteError(err)
	}
	return failure
}

func watchWriteError(err error) error {
	if stderrors.Is(err, syscall.EPIPE) || stderrors.Is(err, io.ErrClosedPipe) {
		// The reader has gone away. There is nowhere to send an end line.
		return stderrors.Join(errors.NewExitError(1), err)
	}
	return errors.WrapWithCode(err, errors.ErrExec, "Couldn't write monitor output",
		"Check that stdout is writable and the destination has space.")
}

type watchLine struct {
	Type      string `json:"type"`
	Timestamp string `json:"timestamp"`
	Hosts     []any  `json:"hosts"`
}

func watchReading(due time.Time, samples []monitor.WatchSample) watchLine {
	out := watchLine{Type: "reading", Timestamp: due.UTC().Format(time.RFC3339), Hosts: make([]any, len(samples))}
	for i, sample := range samples {
		if sample.Late {
			// Late hosts have no online status or latency yet.
			out.Hosts[i] = map[string]any{"name": sample.Alias, "late": true}
			continue
		}
		h := buildMonitorHost(sample.HostResult)
		h.System = nil
		if h.CPU != nil {
			h.CPU.PerCore = nil
		}
		out.Hosts[i] = h
	}
	return out
}
