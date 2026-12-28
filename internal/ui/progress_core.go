package ui

import (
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

// CalculateBarCountsNormalized returns counts for a normalized (0-1) percentage.
func CalculateBarCountsNormalized(percent float64, width int) (filled, empty int) {
	filled = int(percent * float64(width))
	if filled > width {
		filled = width
	}
	empty = width - filled
	return
}
