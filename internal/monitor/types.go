package monitor

import "time"

// HostMetrics contains all collected metrics from a remote host.
type HostMetrics struct {
	Timestamp time.Time
	CPU       CPUMetrics
	RAM       RAMMetrics
	GPU       *GPUMetrics // nil if no GPU
	Disk      DiskMetrics
	Network   []NetworkInterface
	Processes []ProcessInfo
	System    SystemInfo
}

// CPUMetrics contains CPU usage information.
type CPUMetrics struct {
	Percent float64
	Cores   int
	LoadAvg [3]float64
	PerCore []float64 // Per-core usage percentages (Linux only; empty on first sample)
	TempC   float64   // CPU temperature in Celsius (0 = unavailable)
	// FirstSample is set by the collector when no delta baseline existed yet,
	// so Percent misleadingly reads 0. Only Linux CPU usage is delta-based;
	// macOS reads instantaneous usage from `top` and never sets this.
	FirstSample bool
}

// Valid reports whether Percent reflects a real measurement.
func (c CPUMetrics) Valid() bool {
	return !c.FirstSample
}

// DiskMetrics contains root filesystem usage and disk I/O rates.
type DiskMetrics struct {
	UsedBytes        int64
	TotalBytes       int64
	Percent          float64
	ReadBytesPerSec  float64 // Linux only; 0 on first sample or when unavailable
	WriteBytesPerSec float64 // Linux only; 0 on first sample or when unavailable
}

// RAMMetrics contains memory usage information.
type RAMMetrics struct {
	UsedBytes  int64
	TotalBytes int64
	Cached     int64
	Available  int64
}

// GPUMetrics contains GPU usage information (typically from nvidia-smi).
type GPUMetrics struct {
	Name        string
	Percent     float64
	MemoryUsed  int64
	MemoryTotal int64
	Temperature int
	PowerWatts  int
}

// NetworkInterface contains network I/O statistics for a single interface.
type NetworkInterface struct {
	Name       string
	BytesIn    int64
	BytesOut   int64
	PacketsIn  int64
	PacketsOut int64
}

// ProcessInfo contains information about a running process.
type ProcessInfo struct {
	PID     int
	User    string
	CPU     float64 // percentage
	Memory  float64 // percentage
	Time    string  // elapsed time (format varies by platform)
	Command string  // truncated command line
}

// SystemInfo contains general system information.
type SystemInfo struct {
	Hostname string
	OS       string
	Kernel   string
	Uptime   time.Duration
}

// HostLockInfo contains lock status for a host. Holder, Started and Command are
// those of the run that has had the host longest.
type HostLockInfo struct {
	IsLocked bool      // True if a lock is held on this host
	Holder   string    // Description of who holds the lock (user@host)
	Started  time.Time // When the lock was acquired
	Command  string    // Command being executed (if available)

	Slots     int       // How many slots the host has while these runs use it; 1 when one run has the whole host
	SlotsUsed int       // How many of them are taken
	Runs      []LockRun // Every run that has the host, the longest-running first
}

// LockRun is a run that has a host, or some of its slots.
type LockRun struct {
	Holder  string    // Description of whose run it is (user@host), or unknownHolder
	Started time.Time // When it got the host; zero when unknown
	Command string    // Command being executed (if available)
	Slots   []int     // The slots it has, lowest first. A run with the whole host has slot 0 of 1
}

// HostResult is the result of collecting metrics from a single host.
// Used for streaming results from CollectStreaming.
type HostResult struct {
	Alias        string        // Host alias
	Metrics      *HostMetrics  // Collected metrics (nil on error)
	Error        error         // Error if collection failed
	LockInfo     *HostLockInfo // Lock status (nil if not checked or error)
	ConnectedVia string        // SSH alias used to connect (e.g., "m4-tailscale")
	Latency      time.Duration // Actual SSH round-trip latency (from a lightweight probe)
	Platform     Platform      // Detected remote platform (populated by CollectSnapshot)
	NetRates     *NetRates     // Aggregate network throughput (CollectSnapshot only; the TUI derives rates from History)
}

// NetRates holds aggregate network throughput across all non-loopback
// interfaces, in bytes per second.
type NetRates struct {
	RxBytesPerSec float64
	TxBytesPerSec float64
}

// Shared reports whether the host's slots are shared out, rather than one run
// having the whole host.
func (l HostLockInfo) Shared() bool { return l.Slots > 1 }

// SlotUse says how many of the host's slots are taken, as in "2/4 slots".
func (l HostLockInfo) SlotUse() string {
	return formatInt(l.SlotsUsed) + "/" + formatInt(l.Slots) + " slots"
}

// Duration returns how long the lock has been held.
func (l HostLockInfo) Duration() time.Duration {
	if l.Started.IsZero() {
		return 0
	}
	return time.Since(l.Started)
}

// FormatDuration returns a human-readable duration string (e.g., "2m30s").
func (l HostLockInfo) FormatDuration() string { return formatHeldFor(l.Duration()) }

// FormatDuration says how long the run has had the host, like "2m30s", or
// nothing when that isn't known.
func (r LockRun) FormatDuration() string {
	if r.Started.IsZero() {
		return ""
	}
	return formatHeldFor(time.Since(r.Started))
}

// formatHeldFor formats how long a host has been held, like "2m30s".
func formatHeldFor(d time.Duration) string {
	if d < time.Second {
		return "0s"
	}
	// Format as Xm or XmYs
	minutes := int(d.Minutes())
	seconds := int(d.Seconds()) % 60
	if minutes > 0 {
		if seconds > 0 {
			return formatInt(minutes) + "m" + formatInt(seconds) + "s"
		}
		return formatInt(minutes) + "m"
	}
	return formatInt(seconds) + "s"
}

// formatInt converts an integer to a string without importing strconv.
func formatInt(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
