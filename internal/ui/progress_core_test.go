package ui

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestCalculateBarCountsNormalized(t *testing.T) {
	tests := []struct {
		name       string
		percent    float64 // 0.0 to 1.0
		width      int
		wantFilled int
		wantEmpty  int
	}{
		{"zero", 0.0, 10, 0, 10},
		{"fifty", 0.5, 10, 5, 5},
		{"hundred", 1.0, 10, 10, 0},
		{"over hundred clamped", 1.5, 10, 10, 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			filled, empty := CalculateBarCountsNormalized(tt.percent, tt.width)
			assert.Equal(t, tt.wantFilled, filled, "filled count")
			assert.Equal(t, tt.wantEmpty, empty, "empty count")
		})
	}
}

func TestProgressColorProgress(t *testing.T) {
	tests := []struct {
		percent  float64
		expected string
	}{
		{0, string(ColorNeonPink)},      // Pink for low
		{20, string(ColorNeonPink)},     // Pink
		{24.9, string(ColorNeonPink)},   // Pink at boundary
		{25, string(ColorNeonPink)},     // Pink at 25
		{50, string(ColorNeonPurple)},   // Purple at 50
		{74.9, string(ColorNeonPurple)}, // Purple at boundary
		{75, string(ColorNeonCyan)},     // Cyan at 75
		{100, string(ColorNeonCyan)},    // Cyan
	}

	for _, tt := range tests {
		result := ProgressColorProgress(tt.percent)
		assert.Equal(t, tt.expected, string(result), "percent %v", tt.percent)
	}
}

func TestBarConstants(t *testing.T) {
	assert.Equal(t, '▰', BarFilled, "filled block constant")
	assert.Equal(t, '▱', BarEmpty, "empty block constant")
}
