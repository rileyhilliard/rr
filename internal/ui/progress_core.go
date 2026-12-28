package ui

import (
	"strings"

	"github.com/charmbracelet/lipgloss"
)

// Progress bar block characters - Gen Z neon style
const (
	BarFilled = '▰' // Filled square
	BarEmpty  = '▱' // Empty square
)

// ProgressColorProgress returns gradient colors for progress bars.
// Creates a pink -> purple -> cyan gradient effect as progress increases.
func ProgressColorProgress(percent float64) lipgloss.Color {
	switch {
	case percent >= 75:
		return ColorNeonCyan // Cyan at completion
	case percent >= 50:
		return ColorNeonPurple // Purple in middle
	case percent >= 25:
		return ColorNeonPink // Pink in early-mid
	default:
		return ColorNeonPink // Start with pink
	}
}

// ClampPercent clamps a percentage to the 0-100 range.
func ClampPercent(percent float64) float64 {
	if percent < 0 {
		return 0
	}
	if percent > 100 {
		return 100
	}
	return percent
}

// BuildBarString builds the raw bar string (without styling) from filled/empty counts.
// If brackets is true, wraps in [ ].
func BuildBarString(filledCount, emptyCount int, brackets bool) string {
	var sb strings.Builder
	capacity := filledCount + emptyCount
	if brackets {
		capacity += 2
	}
	sb.Grow(capacity)

	if brackets {
		sb.WriteRune('[')
	}

	for i := 0; i < filledCount; i++ {
		sb.WriteRune(BarFilled)
	}
	for i := 0; i < emptyCount; i++ {
		sb.WriteRune(BarEmpty)
	}

	if brackets {
		sb.WriteRune(']')
	}

	return sb.String()
}

// CalculateBarCounts returns the number of filled and empty characters for a bar.
// Percent should be 0-100, width is the total bar width.
func CalculateBarCounts(percent float64, width int) (filled, empty int) {
	filled = int((percent / 100.0) * float64(width))
	empty = width - filled
	return
}

// CalculateBarCountsNormalized returns counts for a normalized (0-1) percentage.
func CalculateBarCountsNormalized(percent float64, width int) (filled, empty int) {
	filled = int(percent * float64(width))
	if filled > width {
		filled = width
	}
	empty = width - filled
	return
}
