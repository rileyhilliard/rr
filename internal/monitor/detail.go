package monitor

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"
)

// Detail view styles
var (
	detailContainerStyle = lipgloss.NewStyle().
				Padding(1, 2)

	detailSectionStyle = lipgloss.NewStyle().
				Border(lipgloss.RoundedBorder()).
				BorderForeground(ColorBorder).
				Padding(0, 1).
				MarginBottom(1)
)

// ProcSortOrder determines how processes are sorted in the table.
type ProcSortOrder int

const (
	ProcSortByCPU ProcSortOrder = iota
	ProcSortByMemory
	ProcSortByPID
)

// String returns the label shown in the Processes section header.
func (p ProcSortOrder) String() string {
	switch p {
	case ProcSortByMemory:
		return "by MEM"
	case ProcSortByPID:
		return "by PID"
	default:
		return "by CPU"
	}
}

// Next cycles to the next process sort order. Only CPU and memory are cycled;
// PID is available as a value but isn't part of the keyboard rotation.
func (p ProcSortOrder) Next() ProcSortOrder {
	if p == ProcSortByCPU {
		return ProcSortByMemory
	}
	return ProcSortByCPU
}

// detailProcessLimit is how many processes the detail view lists. The collector
// gathers more (15); this is the display cap.
const detailProcessLimit = 10

// renderDetailHeader renders the host name and status prominently.
// Includes the running command on a second line when available. The runs that
// share a host are a section of their own (see renderDetailRunsSection).
func (m Model) renderDetailHeader(host string, status HostStatus) string {
	var indicator string
	var indicatorStyle lipgloss.Style
	var statusLabel string

	switch status {
	case StatusIdleState:
		indicator = StatusIdle
		indicatorStyle = StatusIdleStyle
		statusLabel = " Idle"
	case StatusRunningState:
		indicator, indicatorStyle = m.RunningSpinner()
		statusLabel = " Running"
	case StatusUnreachableState:
		indicator = StatusUnreachable
		indicatorStyle = StatusUnreachableStyle
		statusLabel = " Offline"
	}

	hostTitle := lipgloss.NewStyle().
		Foreground(ColorAccent).
		Bold(true).
		Render(host)

	statusText := indicatorStyle.Render(indicator + statusLabel)

	headerLine := fmt.Sprintf("%s  %s", hostTitle, statusText)

	// System info line (OS, kernel, uptime) when populated
	if metrics := m.metrics[host]; metrics != nil {
		if sysLine := renderSystemInfoLine(metrics.System); sysLine != "" {
			headerLine += "\n" + sysLine
		}
	}

	// Add command line for running hosts
	if status == StatusRunningState && m.sharedLock(host) == nil {
		if lockInfo, ok := m.lockInfo[host]; ok && lockInfo != nil && lockInfo.Command != "" {
			cmdStyle := lipgloss.NewStyle().Foreground(ColorTextMuted)
			// Show full command in detail view (more space available)
			cmdLine := cmdStyle.Render("> " + lockInfo.Command)
			return headerLine + "\n" + cmdLine
		}
	}

	return headerLine
}

// renderSystemInfoLine formats OS, kernel, and uptime as a muted single line.
// Returns empty string when no system info has been collected.
func renderSystemInfoLine(sys SystemInfo) string {
	var parts []string
	if sys.OS != "" {
		parts = append(parts, sys.OS)
	}
	if sys.Kernel != "" {
		parts = append(parts, "kernel "+sys.Kernel)
	}
	if sys.Uptime > 0 {
		parts = append(parts, "up "+formatUptime(sys.Uptime))
	}
	if len(parts) == 0 {
		return ""
	}
	return lipgloss.NewStyle().Foreground(ColorTextMuted).Render(strings.Join(parts, " · "))
}

// formatUptime formats an uptime duration as a compact human-readable string.
func formatUptime(d time.Duration) string {
	days := int(d.Hours()) / 24
	hours := int(d.Hours()) % 24
	mins := int(d.Minutes()) % 60
	switch {
	case days > 0:
		return fmt.Sprintf("%dd %dh", days, hours)
	case hours > 0:
		return fmt.Sprintf("%dh %dm", hours, mins)
	default:
		return fmt.Sprintf("%dm", mins)
	}
}

// renderDetailCPUSection renders the CPU section with high-resolution braille graph.
// Inspired by btop's CPU visualization with tall graphs and per-core display.
func (m Model) renderDetailCPUSection(host string, cpu CPUMetrics, width int) string {
	var lines []string

	// Section header with right-aligned percentage (+ temperature when available).
	// The first Linux sample has no delta to measure, so show a placeholder
	// instead of a misleading 0.0%.
	headerValue := fmt.Sprintf("%.1f%%", cpu.Percent)
	if !cpu.Valid() {
		headerValue = renderCPUWarmingUp()
	}
	if cpu.TempC > 0 {
		headerValue += " " + GPUTempStyle(int(cpu.TempC)).Render(fmt.Sprintf("%.0fC", cpu.TempC))
	}
	lines = append(lines, SectionHeader("CPU", headerValue, width))

	// Content area (width - 4 for borders and padding: "│  " on left and " │" on right)
	graphWidth := width - 4
	if graphWidth < 20 {
		graphWidth = 20
	}

	// High-resolution braille graph - 8 rows for detailed visibility
	// Each braille char is 2x4 dots, giving us 32 vertical levels
	// Request full history (300 points = ~10 min at 2s interval) for longer time window
	history := m.history.GetCPUHistory(host, DefaultHistorySize)
	if len(history) > 0 {
		graph := RenderBrailleSparklineWithColorFunc(history, graphWidth, 8, ColorGraph, thresholdColorFunc(m.thresholds.CPU))
		for _, line := range strings.Split(graph, "\n") {
			lines = append(lines, SectionContentLine(line, width))
		}
	} else {
		// Show empty graph placeholder while collecting
		emptyLine := strings.Repeat(" ", graphWidth)
		for i := 0; i < 8; i++ {
			if i == 4 {
				lines = append(lines, SectionContentLine(LabelStyle.Render(centerText("Collecting data...", graphWidth)), width))
			} else {
				lines = append(lines, SectionContentLine(emptyLine, width))
			}
		}
	}

	// Peak/Avg over the same history window shown in the graph
	lines = append(lines, SectionContentLine(LabelStyle.Render(renderPercentStats(history)), width))

	// Per-core heat strip (one colored block per core, btop-style)
	if len(cpu.PerCore) > 0 {
		strip := RenderCoreHeatStrip(cpu.PerCore, graphWidth, thresholdColorFunc(m.thresholds.CPU))
		lines = append(lines, SectionContentLine(strip, width))
	}

	// Load average and cores on same line
	loadText := fmt.Sprintf("Load: %.2f (1m) · %.2f (5m) · %.2f (15m)", cpu.LoadAvg[0], cpu.LoadAvg[1], cpu.LoadAvg[2])
	if cpu.Cores > 0 {
		loadText += fmt.Sprintf("  ·  Cores: %d", cpu.Cores)
	}
	lines = append(lines, SectionContentLine(LabelStyle.Render(loadText), width))

	// Section footer
	lines = append(lines, SectionFooter(width))

	return strings.Join(lines, "\n")
}

// renderPercentStats formats a Peak/Avg summary over a percentage history
// window, matching the latency section's stats line style.
func renderPercentStats(history []float64) string {
	if len(history) == 0 {
		return "Waiting for data..."
	}
	peak, sum := history[0], float64(0)
	for _, v := range history {
		if v > peak {
			peak = v
		}
		sum += v
	}
	avg := sum / float64(len(history))
	return fmt.Sprintf("Peak: %.1f%%  ·  Avg: %.1f%%", peak, avg)
}

// centerText centers a string within the given width
func centerText(s string, width int) string {
	if len(s) >= width {
		return s
	}
	padding := (width - len(s)) / 2
	return strings.Repeat(" ", padding) + s + strings.Repeat(" ", width-len(s)-padding)
}

// padToWidth pads a string with spaces to reach the target visible width.
// Uses lipgloss.Width to account for ANSI codes and unicode characters.
func padToWidth(s string, width int) string {
	visibleWidth := lipgloss.Width(s)
	if visibleWidth >= width {
		return s
	}
	return s + strings.Repeat(" ", width-visibleWidth)
}

// joinSideBySide joins two sections side by side, padding lines to equal heights.
func joinSideBySide(left, right string, halfWidth int) string {
	leftLines := strings.Split(left, "\n")
	rightLines := strings.Split(right, "\n")

	// Handle empty sections
	if left == "" {
		leftLines = []string{}
	}
	if right == "" {
		rightLines = []string{}
	}

	// Pad to same height
	maxLines := len(leftLines)
	if len(rightLines) > maxLines {
		maxLines = len(rightLines)
	}
	for len(leftLines) < maxLines {
		leftLines = append(leftLines, "")
	}
	for len(rightLines) < maxLines {
		rightLines = append(rightLines, "")
	}

	var result strings.Builder
	for i := 0; i < maxLines; i++ {
		leftLine := padToWidth(leftLines[i], halfWidth)
		rightLine := padToWidth(rightLines[i], halfWidth)
		result.WriteString(leftLine)
		result.WriteString(" ")
		result.WriteString(rightLine)
		result.WriteString("\n")
	}
	return result.String()
}

// renderDetailLatencySection renders the latency section with a sparkline graph.
func (m Model) renderDetailLatencySection(host string, width int) string {
	var lines []string

	// Get current latency
	latencyDur, ok := m.latency[host]
	latencyMs := float64(0)
	if ok && latencyDur > 0 {
		latencyMs = float64(latencyDur.Milliseconds())
	}

	// Section header with right-aligned latency value and quality
	var headerValue string
	if latencyMs > 0 {
		headerValue = fmt.Sprintf("%s %s",
			LatencyStyle(latencyMs).Render(fmt.Sprintf("%.0fms", latencyMs)),
			LabelStyle.Render(LatencyQualityText(latencyMs)))
	} else {
		headerValue = LabelStyle.Render("--")
	}
	lines = append(lines, SectionHeader("Latency", headerValue, width))

	// Content area (width - 4 for borders and padding)
	contentWidth := width - 4
	if contentWidth < 20 {
		contentWidth = 20
	}

	// Braille graph with y-axis - 8 rows to match CPU section height
	history := m.history.GetLatencyHistory(host, DefaultHistorySize)
	if len(history) > 0 {
		// Reserve space for y-axis labels (7 chars for label + 1 space = 8 total)
		// Labels like "1234ms" (6 chars) or "12.5s" (5 chars)
		axisLabelWidth := 7
		graphWidth := contentWidth - axisLabelWidth - 1 // -1 for space between label and graph
		if graphWidth < 10 {
			graphWidth = 10
		}

		// Apply moving average to smooth latency data while preserving shape.
		// This makes the graph more readable - trends are visible without wild spikes.
		// Window of 5 samples smooths noise while keeping increases/decreases visible.
		smoothedHistory := SmoothWithMovingAverage(history, 5)

		// Render graph with y-axis labels
		formatLatency := func(v float64) string {
			if v >= 1000 {
				return fmt.Sprintf("%.1fs", v/1000)
			}
			return fmt.Sprintf("%.0fms", v)
		}
		// Use LatencyColor for per-column coloring based on latency thresholds
		// Green = fast (<50ms), Yellow = normal (<200ms), Orange = slow (<500ms), Red = degraded
		// forceZeroMin=true so 950ms shows partway up the graph, not at the bottom
		graph := RenderGraphWithYAxis(smoothedHistory, graphWidth, 8, ColorGraph, formatLatency, axisLabelWidth, LatencyColor, true)
		for _, line := range strings.Split(graph, "\n") {
			lines = append(lines, SectionContentLine(line, width))
		}
	} else {
		// Show empty graph placeholder while collecting
		emptyLine := strings.Repeat(" ", contentWidth)
		for i := 0; i < 8; i++ {
			if i == 4 {
				lines = append(lines, SectionContentLine(LabelStyle.Render(centerText("Collecting data...", contentWidth)), width))
			} else {
				lines = append(lines, SectionContentLine(emptyLine, width))
			}
		}
	}

	// Latency stats line
	var statsText string
	if len(history) > 0 {
		// Calculate min/max/avg from recent history
		minVal, maxVal, sum := history[0], history[0], float64(0)
		for _, v := range history {
			if v < minVal {
				minVal = v
			}
			if v > maxVal {
				maxVal = v
			}
			sum += v
		}
		avg := sum / float64(len(history))
		statsText = fmt.Sprintf("Min: %.0fms  ·  Avg: %.0fms  ·  Max: %.0fms", minVal, avg, maxVal)
	} else {
		statsText = "Waiting for data..."
	}
	lines = append(lines, SectionContentLine(LabelStyle.Render(statsText), width))

	// Section footer
	lines = append(lines, SectionFooter(width))

	return strings.Join(lines, "\n")
}

// renderDetailRAMSection renders the RAM section with a visual bar graph.
func (m Model) renderDetailRAMSection(host string, ram RAMMetrics, width int) string {
	var lines []string

	// Calculate percentage
	var percent float64
	if ram.TotalBytes > 0 {
		percent = float64(ram.UsedBytes) / float64(ram.TotalBytes) * 100
	}

	// Section header with right-aligned percentage
	pctText := fmt.Sprintf("%.1f%%", percent)
	lines = append(lines, SectionHeader("Memory", pctText, width))

	// Content area (width - 4 for borders and padding)
	barWidth := width - 4
	if barWidth < 10 {
		barWidth = 10
	}

	// Multi-row visual bar for better granularity (6 rows tall for better visibility)
	// Request full history for ~10 min time window
	history := m.history.GetRAMHistory(host, DefaultHistorySize)
	if len(history) > 0 {
		graph := RenderBrailleSparklineWithColorFunc(history, barWidth, 6, ColorGraph, thresholdColorFunc(m.thresholds.RAM))
		for _, line := range strings.Split(graph, "\n") {
			lines = append(lines, SectionContentLine(line, width))
		}
	} else {
		// Show current value as a solid bar while collecting history
		bar := RenderGradientBarWithColorFunc(barWidth, percent, thresholdColorFunc(m.thresholds.RAM))
		lines = append(lines, SectionContentLine(bar, width))
	}

	// Memory breakdown - compact single line
	usedStr := formatBytes(ram.UsedBytes)
	totalStr := formatBytes(ram.TotalBytes)
	memText := fmt.Sprintf("%s / %s", usedStr, totalStr)
	if ram.Available > 0 {
		memText += fmt.Sprintf("  ·  Avail: %s", formatBytes(ram.Available))
	}
	lines = append(lines, SectionContentLine(LabelStyle.Render(memText), width))

	// Section footer
	lines = append(lines, SectionFooter(width))

	return strings.Join(lines, "\n")
}

// renderDetailGPUSection renders GPU details with braille sparkline graph (matches CPU style).
func (m Model) renderDetailGPUSection(host string, gpu *GPUMetrics, width int) string {
	var lines []string

	// Section header with right-aligned percentage
	// Include GPU name in title if available
	title := "GPU"
	if gpu.Name != "" {
		title = fmt.Sprintf("GPU (%s)", gpu.Name)
	}
	pctText := thresholdStyle(gpu.Percent, m.thresholds.GPU).Render(fmt.Sprintf("%.1f%%", gpu.Percent))
	lines = append(lines, SectionHeader(title, pctText, width))

	// Content area (width - 4 for borders and padding)
	graphWidth := width - 4
	if graphWidth < 10 {
		graphWidth = 10
	}

	// 8-row braille graph to match CPU section
	gpuHistory := m.history.GetGPUHistory(host, DefaultHistorySize)
	if len(gpuHistory) > 0 {
		graph := RenderBrailleSparklineWithColorFunc(gpuHistory, graphWidth, 8, ColorGraph, thresholdColorFunc(m.thresholds.GPU))
		for _, line := range strings.Split(graph, "\n") {
			lines = append(lines, SectionContentLine(line, width))
		}
	} else {
		// Show empty graph placeholder while collecting
		emptyLine := strings.Repeat(" ", graphWidth)
		for i := 0; i < 8; i++ {
			if i == 4 {
				lines = append(lines, SectionContentLine(LabelStyle.Render(centerText("Collecting data...", graphWidth)), width))
			} else {
				lines = append(lines, SectionContentLine(emptyLine, width))
			}
		}
	}

	// Peak/Avg over the same history window shown in the graph
	lines = append(lines, SectionContentLine(LabelStyle.Render(renderPercentStats(gpuHistory)), width))

	// VRAM, temp, power on one line
	var details []string
	if gpu.MemoryTotal > 0 {
		vramPercent := float64(gpu.MemoryUsed) / float64(gpu.MemoryTotal) * 100
		details = append(details, fmt.Sprintf("VRAM: %s / %s (%.0f%%)", formatBytes(gpu.MemoryUsed), formatBytes(gpu.MemoryTotal), vramPercent))
	}
	if gpu.Temperature > 0 {
		tempStyle := GPUTempStyle(gpu.Temperature)
		details = append(details, tempStyle.Render(fmt.Sprintf("%dC", gpu.Temperature)))
	}
	if gpu.PowerWatts > 0 {
		details = append(details, fmt.Sprintf("%dW", gpu.PowerWatts))
	}
	if len(details) > 0 {
		lines = append(lines, SectionContentLine(LabelStyle.Render(strings.Join(details, "  ·  ")), width))
	}

	// Section footer
	lines = append(lines, SectionFooter(width))

	return strings.Join(lines, "\n")
}

// renderDetailDiskSection renders root filesystem usage with a gradient bar
// plus read/write rates when available.
func (m Model) renderDetailDiskSection(disk DiskMetrics, width int) string {
	var lines []string

	// Section header with right-aligned percentage
	pctText := fmt.Sprintf("%.1f%%", disk.Percent)
	lines = append(lines, SectionHeader("Disk", pctText, width))

	// Content area (width - 4 for borders and padding)
	barWidth := width - 4
	if barWidth < 10 {
		barWidth = 10
	}

	// Usage gradient bar with fixed disk thresholds
	bar := RenderGradientBarWithColorFunc(barWidth, disk.Percent, thresholdColorFunc(diskThresholds))
	lines = append(lines, SectionContentLine(bar, width))

	// Usage breakdown plus I/O rates when available
	detailText := fmt.Sprintf("%s / %s", formatBytes(disk.UsedBytes), formatBytes(disk.TotalBytes))
	if disk.ReadBytesPerSec > 0 || disk.WriteBytesPerSec > 0 {
		detailText += fmt.Sprintf("  ·  R: %s  ·  W: %s",
			FormatRate(disk.ReadBytesPerSec), FormatRate(disk.WriteBytesPerSec))
	}
	lines = append(lines, SectionContentLine(LabelStyle.Render(detailText), width))

	// Section footer
	lines = append(lines, SectionFooter(width))

	return strings.Join(lines, "\n")
}

// renderDetailNetworkSection renders network with rates and activity graph.
func (m Model) renderDetailNetworkSection(host string, width int) string {
	var lines []string

	// Get total rates
	inRate, outRate := m.history.GetTotalNetworkRate(host, m.interval.Seconds())

	// Section header with rates
	downArrow := lipgloss.NewStyle().Foreground(ColorAccent).Render("↓")
	upArrow := lipgloss.NewStyle().Foreground(ColorAccent).Render("↑")
	rateText := fmt.Sprintf("%s%s  %s%s", downArrow, FormatRate(inRate), upArrow, FormatRate(outRate))
	lines = append(lines, SectionHeader("Network", rateText, width))

	// Content area (width - 4 for borders and padding)
	contentWidth := width - 4
	if contentWidth < 10 {
		contentWidth = 10
	}

	// Get network rate history for visualization (~10 min window)
	// Use linear rates (actual bytes/sec) so the graph height reflects actual throughput
	netHistory := m.history.GetNetworkRateHistoryLinear(host, DefaultHistorySize, m.interval.Seconds())
	if len(netHistory) > 0 {
		// Reserve space for y-axis labels (10 chars for label + 1 space = 11 total)
		// Labels like "100 MB/s" (8 chars) or "1.5 GB/s" (8 chars)
		axisLabelWidth := 10
		graphWidth := contentWidth - axisLabelWidth - 1 // -1 for space between label and graph
		if graphWidth < 10 {
			graphWidth = 10
		}

		// Get the peak rate from history for stable y-axis scaling
		peakRate := m.history.GetPeakNetworkRate(host, DefaultHistorySize, m.interval.Seconds())
		if peakRate < 1024 {
			peakRate = 1024 // minimum 1 KB/s for display
		}

		// Normalize the linear rates to 0-100 percentage based on peak
		// This way the graph fills the full height when at peak rate
		normalizedHistory := make([]float64, len(netHistory))
		for i, rate := range netHistory {
			if peakRate > 0 {
				normalizedHistory[i] = (rate / peakRate) * 100
			}
		}

		// Format function shows actual rates on y-axis
		formatNetRate := func(v float64) string {
			// v is 0-100 percentage, convert back to actual rate for display
			actualRate := (v / 100) * peakRate
			return FormatRate(actualRate)
		}
		// Use constant accent color - network activity isn't inherently "bad" at high values
		constantColor := func(_ float64) lipgloss.Color { return ColorAccent }
		graph := RenderGraphWithYAxis(normalizedHistory, graphWidth, 6, ColorGraph, formatNetRate, axisLabelWidth, constantColor, false)
		for _, line := range strings.Split(graph, "\n") {
			lines = append(lines, SectionContentLine(line, width))
		}
	} else {
		// Calculate activity percentage (log scale for visibility) as fallback
		totalRate := inRate + outRate
		var activityPercent float64
		if totalRate > 100*1024*1024 { // > 100 MB/s
			activityPercent = 100
		} else if totalRate > 10*1024*1024 { // > 10 MB/s
			activityPercent = 80
		} else if totalRate > 1024*1024 { // > 1 MB/s
			activityPercent = 60
		} else if totalRate > 100*1024 { // > 100 KB/s
			activityPercent = 40
		} else if totalRate > 10*1024 { // > 10 KB/s
			activityPercent = 20
		} else if totalRate > 1024 { // > 1 KB/s
			activityPercent = 10
		} else if totalRate > 0 {
			activityPercent = 5
		}

		bar := RenderGradientBar(contentWidth, activityPercent, ColorGraph)
		lines = append(lines, SectionContentLine(bar, width))
	}

	// Status text
	totalRate := inRate + outRate
	var statusText string
	if totalRate == 0 {
		statusText = "idle"
	} else {
		statusText = fmt.Sprintf("Total: %s", FormatRate(totalRate))
	}
	lines = append(lines, SectionContentLine(LabelStyle.Render(statusText), width))

	// Section footer
	lines = append(lines, SectionFooter(width))

	return strings.Join(lines, "\n")
}

// renderDetailProcessSection renders the process table with consistent styling.
func (m Model) renderDetailProcessSection(procs []ProcessInfo, cores, width int) string {
	var lines []string

	// Section header shows the active sort (cycled with 'p')
	lines = append(lines, SectionHeader("Processes", m.procSortOrder.String(), width))

	// Sort by the active order
	sorted := make([]ProcessInfo, len(procs))
	copy(sorted, procs)
	// Stable so rows tied on the sort key (lots of 0.0% CPU entries) don't
	// shuffle between refreshes.
	sort.SliceStable(sorted, func(i, j int) bool {
		switch m.procSortOrder {
		case ProcSortByMemory:
			return sorted[i].Memory > sorted[j].Memory
		case ProcSortByPID:
			return sorted[i].PID < sorted[j].PID
		default:
			return sorted[i].CPU > sorted[j].CPU
		}
	})

	// Table header
	headerStyle := lipgloss.NewStyle().Foreground(ColorTextMuted)
	header := fmt.Sprintf("%-6s %-10s %6s %6s  %s", "PID", "USER", "CPU%", "MEM%", "COMMAND")
	lines = append(lines, SectionContentLine(headerStyle.Render(header), width))

	maxProcs := detailProcessLimit
	if len(sorted) < maxProcs {
		maxProcs = len(sorted)
	}

	for i := 0; i < maxProcs; i++ {
		proc := sorted[i]

		// Truncate user and command
		user := proc.User
		if len(user) > 10 {
			user = user[:9] + "+"
		}

		cmd := proc.Command
		cmdWidth := width - 40
		if cmdWidth < 10 {
			cmdWidth = 10
		}
		if len(cmd) > cmdWidth {
			cmd = cmd[:cmdWidth-3] + "..."
		}

		// Color CPU (scaled to host capacity) and MEM by configured thresholds
		cpuColor := m.processCPUColor(proc.CPU, cores)
		memColor := MetricColorWithThresholds(proc.Memory, m.thresholds.RAM.Warning, m.thresholds.RAM.Critical)
		cpuStyle := lipgloss.NewStyle().Foreground(cpuColor)
		memStyle := lipgloss.NewStyle().Foreground(memColor)

		line := fmt.Sprintf("%-6d %-10s %s %s  %s",
			proc.PID,
			user,
			cpuStyle.Render(fmt.Sprintf("%5.1f%%", proc.CPU)),
			memStyle.Render(fmt.Sprintf("%5.1f%%", proc.Memory)),
			cmd)
		lines = append(lines, SectionContentLine(line, width))
	}

	// Section footer
	lines = append(lines, SectionFooter(width))

	return strings.Join(lines, "\n")
}

// renderDetailFooter renders navigation hints for the detail view.
func (m Model) renderDetailFooter() string {
	hints := []string{"Esc:back", "p:proc sort", "?:help", "q:quit"}
	return FooterStyle.Render(strings.Join(hints, "  "))
}

// generateDetailContent builds the scrollable content for the detail view.
// This is separated so it can be called from Update to set viewport content.
func (m Model) generateDetailContent() string {
	host := m.SelectedHost()
	if host == "" {
		return ""
	}

	metrics := m.metrics[host]
	contentWidth := m.width - 4 // Account for container padding (2 left, 2 right)
	if contentWidth < 40 {
		contentWidth = 40
	}

	var content strings.Builder

	// If no metrics, show waiting message
	if metrics == nil {
		content.WriteString(detailSectionStyle.Width(contentWidth).Render(
			LabelStyle.Render("Waiting for metrics data...")))
		return content.String()
	}

	if lockInfo := m.sharedLock(host); lockInfo != nil {
		content.WriteString(renderDetailRunsSection(lockInfo, contentWidth))
		content.WriteString("\n")
	}

	halfWidth := (contentWidth - 1) / 2 // -1 for the space between sections

	// 1. CPU and GPU side by side (or just CPU if no GPU)
	if contentWidth >= 80 {
		if metrics.GPU != nil {
			// CPU | GPU side by side
			cpuSection := m.renderDetailCPUSection(host, metrics.CPU, halfWidth)
			gpuSection := m.renderDetailGPUSection(host, metrics.GPU, halfWidth)
			content.WriteString(joinSideBySide(cpuSection, gpuSection, halfWidth))
		} else {
			// No GPU - just CPU full width
			cpuSection := m.renderDetailCPUSection(host, metrics.CPU, contentWidth)
			content.WriteString(cpuSection)
			content.WriteString("\n")
		}
	} else {
		// Single column for narrow terminals
		cpuSection := m.renderDetailCPUSection(host, metrics.CPU, contentWidth)
		content.WriteString(cpuSection)
		content.WriteString("\n")
		if metrics.GPU != nil {
			gpuSection := m.renderDetailGPUSection(host, metrics.GPU, contentWidth)
			content.WriteString(gpuSection)
			content.WriteString("\n")
		}
	}

	// 2. Processes and Latency side by side
	if contentWidth >= 80 {
		procSection := ""
		if len(metrics.Processes) > 0 {
			procSection = m.renderDetailProcessSection(metrics.Processes, metrics.CPU.Cores, halfWidth)
		}
		latSection := m.renderDetailLatencySection(host, halfWidth)
		content.WriteString(joinSideBySide(procSection, latSection, halfWidth))
	} else {
		// Single column for narrow terminals
		if len(metrics.Processes) > 0 {
			procSection := m.renderDetailProcessSection(metrics.Processes, metrics.CPU.Cores, contentWidth)
			content.WriteString(procSection)
			content.WriteString("\n")
		}
		latSection := m.renderDetailLatencySection(host, contentWidth)
		content.WriteString(latSection)
		content.WriteString("\n")
	}

	// 3. Memory and Network side by side (or stacked on narrow terminals)
	if contentWidth >= 80 {
		ramSection := m.renderDetailRAMSection(host, metrics.RAM, halfWidth)
		netSection := m.renderDetailNetworkSection(host, halfWidth)
		content.WriteString(joinSideBySide(ramSection, netSection, halfWidth))
	} else {
		// Single column for narrow terminals
		ramSection := m.renderDetailRAMSection(host, metrics.RAM, contentWidth)
		content.WriteString(ramSection)
		content.WriteString("\n")

		netSection := m.renderDetailNetworkSection(host, contentWidth)
		content.WriteString(netSection)
		content.WriteString("\n")
	}

	// 4. Disk (usage bar + I/O rates) on its own row when data is available
	if metrics.Disk.TotalBytes > 0 {
		diskSection := m.renderDetailDiskSection(metrics.Disk, contentWidth)
		content.WriteString(diskSection)
		content.WriteString("\n")
	}

	return content.String()
}

// renderDetailViewWithViewport renders the detail view with viewport scrolling support.
// The viewport allows scrolling when content exceeds the visible area.
func (m Model) renderDetailViewWithViewport() string {
	host := m.SelectedHost()
	if host == "" {
		return LabelStyle.Render("No host selected")
	}

	// Build the header (fixed at top)
	status := m.status[host]
	header := m.renderDetailHeader(host, status)

	// Build the footer with scroll indicator
	footer := m.renderDetailFooterWithScroll()

	// If viewport is ready, use it for scrolling
	if m.viewportReady {
		// The content should already be set via updateDetailViewportContent
		return fmt.Sprintf("%s\n\n%s\n%s",
			detailContainerStyle.Render(header),
			m.detailViewport.View(),
			footer,
		)
	}

	// Fallback: render without viewport
	content := m.generateDetailContent()
	return detailContainerStyle.Render(fmt.Sprintf("%s\n\n%s\n\n%s", header, content, m.renderDetailFooter()))
}

// updateDetailViewportContent updates the viewport with the current detail content.
// This must be called when entering detail view or when content changes.
func (m *Model) updateDetailViewportContent() {
	if m.viewportReady {
		content := m.generateDetailContent()
		m.detailViewport.SetContent(content)
	}
}

// renderDetailFooterWithScroll renders the footer with scroll position indicator.
func (m Model) renderDetailFooterWithScroll() string {
	var hints []string

	// Add scroll indicator if viewport is ready and content is scrollable
	if m.viewportReady && m.detailViewport.TotalLineCount() > m.detailViewport.Height {
		scrollPercent := m.detailViewport.ScrollPercent() * 100
		hints = append(hints, fmt.Sprintf("%.0f%%", scrollPercent))
		hints = append(hints, "j/k:scroll")
	}

	hints = append(hints, "Esc:back", "p:proc sort", "?:help", "q:quit")
	return FooterStyle.Render(strings.Join(hints, "  "))
}
