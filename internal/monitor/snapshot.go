package monitor

import (
	"context"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rileyhilliard/rr/internal/host"
)

// snapshotInterval is the wall-clock gap between the two samples taken by
// BuildSnapshotCommand. Delta rates are divided by this, except on macOS,
// where the gap is measured (see darwinSampleInterval).
const snapshotInterval = SnapshotSleepSeconds * time.Second

// CollectSnapshot gathers one complete, delta-accurate reading from every
// configured host in parallel and returns the results sorted by alias.
//
// Unlike CollectStreaming (which relies on the TUI polling repeatedly for
// deltas), this issues a single SSH command per host that samples the
// delta-based sources twice, at least a second apart. CPU%, per-core usage,
// disk I/O rates and network rates are therefore real on the very first call.
// Each host gets the gap between samples on top of the collection timeout.
func (c *Collector) CollectSnapshot(ctx context.Context) []HostResult {
	aliases := c.Hosts()
	results := make([]HostResult, len(aliases))

	var wg sync.WaitGroup
	for i, alias := range aliases {
		wg.Add(1)
		go func(idx int, alias string) {
			defer wg.Done()

			hostCtx, cancel := context.WithTimeout(ctx, c.timeout+snapshotInterval)
			defer cancel()

			results[idx] = c.snapshotOne(hostCtx, alias)
		}(i, alias)
	}
	wg.Wait()

	sort.Slice(results, func(i, j int) bool { return results[i].Alias < results[j].Alias })
	return results
}

// snapshotOne runs the double-sampling snapshot command against a single host.
func (c *Collector) snapshotOne(ctx context.Context, alias string) HostResult {
	result := HostResult{Alias: alias}

	select {
	case <-ctx.Done():
		result.Error = ctx.Err()
		return result
	default:
	}

	if c.hosts[alias].Local {
		platform, out, err := c.runLocal(ctx, c.buildSnapshot)
		result.Platform = platform
		if err != nil {
			result.Error = err
			return result
		}
		result.Metrics, result.LockInfo, result.NetRates = c.parseSnapshotOutput(alias, platform, out)
		result.ConnectedVia = host.LocalAlias
		return result
	}

	run, err := c.runRemote(ctx, alias, BuildSnapshotCommand)
	result.Platform = run.platform
	result.Latency = run.latency
	if err != nil {
		result.Error = err
		return result
	}
	result.Metrics, result.LockInfo, result.NetRates = c.parseSnapshotOutput(alias, run.platform, run.output)
	result.ConnectedVia = c.pool.GetConnectedVia(alias)
	return result
}

// parseSnapshotOutput splits the snapshot output into the priming sections and
// the regular metrics sections, seeds the per-host delta state from the
// priming sample, then reuses the normal parsers on the second sample.
func (c *Collector) parseSnapshotOutput(alias string, platform Platform, output string) (*HostMetrics, *HostLockInfo, *NetRates) {
	sections := strings.Split(output, OutputSeparator+"\n")

	prime := SnapshotPrimeSections(platform)
	if len(sections) <= prime {
		// Truncated output (host died mid-command): fall back to parsing what
		// we have as a plain single sample rather than dropping it entirely.
		metrics, lockInfo := c.parseOutput(alias, platform, output)
		return metrics, lockInfo, nil
	}

	// On Linux the sleep runs after the last priming separator, so its (empty)
	// output is the head of the first regular section.
	primeSections, regular := sections[:prime], sections[prime:]
	rest := strings.Join(regular, OutputSeparator+"\n")

	// Seed delta state from the first sample, timestamped one interval back so
	// the rate math divides by the real gap.
	primeAt := time.Now().Add(-snapshotInterval)
	netInterval := snapshotInterval
	var primeNet []NetworkInterface
	if platform == PlatformDarwin {
		primeNet = c.seedDarwinSnapshot(primeSections)
		if len(regular) > darwinNetworkSection {
			netInterval = darwinSampleInterval(primeSections[0], regular[darwinNetworkSection])
		}
	} else {
		primeNet = c.seedLinuxSnapshot(alias, primeSections, primeAt)
	}

	metrics, lockInfo := c.parseOutput(alias, platform, rest)

	var rates *NetRates
	if metrics != nil {
		rates = networkRatesFromSamples(primeNet, metrics.Network, netInterval)
	}
	return metrics, lockInfo, rates
}

// seedLinuxSnapshot feeds the priming /proc/stat and /proc/diskstats samples
// into the collector's delta state and returns the priming network counters.
// Sections: 0=/proc/stat, 1=/proc/net/dev, 2=/proc/diskstats.
func (c *Collector) seedLinuxSnapshot(alias string, sections []string, at time.Time) []NetworkInterface {
	if len(sections) > 0 {
		// Discarded: the first sample has no predecessor, so its only effect
		// is storing prevJiffies/prevCoreJiffies for the second sample.
		_, _ = c.parseLinuxCPUWithDelta(alias, strings.TrimSpace(sections[0]), "")
	}
	if len(sections) > 2 {
		_, _ = c.parseLinuxDiskIOWithDelta(alias, strings.TrimSpace(sections[2]), at)
	}
	if len(sections) > 1 {
		if net, err := parseLinuxNetwork(strings.TrimSpace(sections[1])); err == nil {
			return net
		}
	}
	return nil
}

// darwinClockRe extracts the microseconds from darwinClockCommand's output,
// e.g. `kern.monotonicclock_usecs: 9911803164581 34930939425201`.
var darwinClockRe = regexp.MustCompile(`kern\.monotonicclock_usecs:\s*(\d+)`)

// darwinSampleInterval returns the time between two netstat sections, from the
// clock reading in each. top runs between them and takes longer the busier the
// host is, so assuming a fixed gap would overstate the rates. Without both
// readings it returns snapshotInterval, the gap top is asked for.
func darwinSampleInterval(first, second string) time.Duration {
	start, okStart := parseDarwinClock(first)
	end, okEnd := parseDarwinClock(second)
	if !okStart || !okEnd || end <= start {
		return snapshotInterval
	}
	return end - start
}

// parseDarwinClock returns the clock reading in a netstat section, if any.
func parseDarwinClock(section string) (time.Duration, bool) {
	match := darwinClockRe.FindStringSubmatch(section)
	if match == nil {
		return 0, false
	}
	usecs, err := strconv.ParseInt(match[1], 10, 64)
	if err != nil {
		return 0, false
	}
	return time.Duration(usecs) * time.Microsecond, true
}

// seedDarwinSnapshot returns the priming netstat counters. top takes its own
// two samples for CPU and there is no disk counter section, so nothing needs
// to enter the delta maps.
func (c *Collector) seedDarwinSnapshot(sections []string) []NetworkInterface {
	if len(sections) == 0 {
		return nil
	}
	if net, err := parseDarwinNetwork(strings.TrimSpace(sections[0])); err == nil {
		return net
	}
	return nil
}

// networkRatesFromSamples computes aggregate rx/tx bytes per second from two
// interface counter samples, skipping loopback and interfaces missing from
// either sample. Counter resets (negative deltas) contribute zero.
func networkRatesFromSamples(prev, cur []NetworkInterface, interval time.Duration) *NetRates {
	seconds := interval.Seconds()
	if seconds <= 0 || len(prev) == 0 || len(cur) == 0 {
		return nil
	}

	prevByName := make(map[string]NetworkInterface, len(prev))
	for _, iface := range prev {
		prevByName[iface.Name] = iface
	}

	rates := &NetRates{}
	for _, iface := range cur {
		if iface.Name == "lo" || iface.Name == "lo0" {
			continue
		}
		before, ok := prevByName[iface.Name]
		if !ok {
			continue
		}
		if d := iface.BytesIn - before.BytesIn; d > 0 {
			rates.RxBytesPerSec += float64(d) / seconds
		}
		if d := iface.BytesOut - before.BytesOut; d > 0 {
			rates.TxBytesPerSec += float64(d) / seconds
		}
	}
	return rates
}
