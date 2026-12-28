package ui

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseRsyncProgress(t *testing.T) {
	tests := []struct {
		name     string
		line     string
		expected *SyncProgress
	}{
		{
			name: "basic progress",
			line: "    1,234,567  45%    5.67MB/s    0:01:23",
			expected: &SyncProgress{
				Percent:          0.45,
				BytesTransferred: 1234567,
				Speed:            "5.67MB/s",
				ETA:              "0:01:23",
			},
		},
		{
			name: "with file counts",
			line: "    1,234,567  45%    5.67MB/s    0:01:23 (xfr#123, to-chk=456/789)",
			expected: &SyncProgress{
				Percent:          0.45,
				BytesTransferred: 1234567,
				Speed:            "5.67MB/s",
				ETA:              "0:01:23",
				FilesTransferred: 123,
				TotalFiles:       789,
			},
		},
		{
			name: "100% complete",
			line: "   50,000,000 100%   25.00MB/s    0:00:02",
			expected: &SyncProgress{
				Percent:          1.0,
				BytesTransferred: 50000000,
				Speed:            "25.00MB/s",
				ETA:              "0:00:02",
			},
		},
		{
			name: "ir-chk format",
			line: "      123,456  67%  800.00kB/s    0:00:45 (xfr#5, ir-chk=100/300)",
			expected: &SyncProgress{
				Percent:          0.67,
				BytesTransferred: 123456,
				Speed:            "800.00kB/s",
				ETA:              "0:00:45",
				FilesTransferred: 5,
				TotalFiles:       300,
			},
		},
		{
			name:     "empty line",
			line:     "",
			expected: nil,
		},
		{
			name:     "non-progress line",
			line:     "sending incremental file list",
			expected: nil,
		},
		{
			name:     "file list line",
			line:     "./some/file.txt",
			expected: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := parseRsyncProgress(tt.line)

			if tt.expected == nil {
				assert.Nil(t, result)
				return
			}

			require.NotNil(t, result, "Expected progress to be parsed")
			assert.InDelta(t, tt.expected.Percent, result.Percent, 0.01)
			assert.Equal(t, tt.expected.BytesTransferred, result.BytesTransferred)
			assert.Equal(t, tt.expected.Speed, result.Speed)
			assert.Equal(t, tt.expected.ETA, result.ETA)
			assert.Equal(t, tt.expected.FilesTransferred, result.FilesTransferred)
			assert.Equal(t, tt.expected.TotalFiles, result.TotalFiles)
		})
	}
}

func TestFormatBytesUI(t *testing.T) {
	tests := []struct {
		bytes    int64
		expected string
	}{
		{500, "500B"},
		{1024, "1.0KB"},
		{1536, "1.5KB"},
		{1024 * 1024, "1.0MB"},
		{1024 * 1024 * 512, "512.0MB"},
		{1024 * 1024 * 1024, "1.0GB"},
		{1024 * 1024 * 1024 * 2, "2.0GB"},
	}

	for _, tt := range tests {
		t.Run(tt.expected, func(t *testing.T) {
			result := formatBytes(tt.bytes)
			assert.Equal(t, tt.expected, result)
		})
	}
}
