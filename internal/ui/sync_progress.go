package ui

import (
	"fmt"
	"strings"
)

// SyncProgress represents the current state of a file sync operation.
type SyncProgress struct {
	Percent          float64 // 0.0 to 1.0
	BytesTransferred int64
	Speed            string
	ETA              string
	FilesTransferred int
	TotalFiles       int
}

// formatBytes formats bytes in a compact form.
func formatBytes(bytes int64) string {
	const (
		KB = 1024
		MB = KB * 1024
		GB = MB * 1024
	)

	switch {
	case bytes >= GB:
		return fmt.Sprintf("%.1fGB", float64(bytes)/float64(GB))
	case bytes >= MB:
		return fmt.Sprintf("%.1fMB", float64(bytes)/float64(MB))
	case bytes >= KB:
		return fmt.Sprintf("%.1fKB", float64(bytes)/float64(KB))
	default:
		return fmt.Sprintf("%dB", bytes)
	}
}

// parseRsyncProgress parses a line of rsync --info=progress2 output.
// Returns nil if the line doesn't contain progress info.
func parseRsyncProgress(line string) *SyncProgress {
	// Import the sync package's parser would create a cycle,
	// so we duplicate the minimal parsing logic here.
	line = strings.TrimSpace(line)
	if line == "" {
		return nil
	}

	// Look for the percentage marker
	if !strings.Contains(line, "%") {
		return nil
	}

	// Split by whitespace
	fields := strings.Fields(line)
	if len(fields) < 4 {
		return nil
	}

	// Find the percentage field
	var pctIdx int
	for i, f := range fields {
		if strings.HasSuffix(f, "%") {
			pctIdx = i
			break
		}
	}

	if pctIdx == 0 || pctIdx >= len(fields)-2 {
		return nil
	}

	// Parse percentage
	pctStr := strings.TrimSuffix(fields[pctIdx], "%")
	var pct int
	if _, err := fmt.Sscanf(pctStr, "%d", &pct); err != nil {
		return nil
	}

	// Parse bytes (field before percentage, remove commas)
	bytesStr := strings.ReplaceAll(fields[pctIdx-1], ",", "")
	var bytes int64
	if _, err := fmt.Sscanf(bytesStr, "%d", &bytes); err != nil {
		bytes = 0
	}

	// Speed and ETA follow percentage
	speed := ""
	eta := ""
	if pctIdx+1 < len(fields) {
		speed = fields[pctIdx+1]
	}
	if pctIdx+2 < len(fields) {
		eta = fields[pctIdx+2]
		// Strip any trailing parenthetical info
		if idx := strings.Index(eta, "("); idx > 0 {
			eta = eta[:idx]
		}
	}

	// Parse file counts from (xfr#N, to-chk=M/T) format
	var filesTransferred, totalFiles int
	for _, f := range fields {
		if strings.HasPrefix(f, "(xfr#") {
			_, _ = fmt.Sscanf(f, "(xfr#%d,", &filesTransferred)
		}
		if strings.Contains(f, "-chk=") {
			var remaining int
			if strings.Contains(f, "to-chk=") {
				_, _ = fmt.Sscanf(f, "to-chk=%d/%d)", &remaining, &totalFiles)
			} else if strings.Contains(f, "ir-chk=") {
				_, _ = fmt.Sscanf(f, "ir-chk=%d/%d)", &remaining, &totalFiles)
			}
		}
	}

	return &SyncProgress{
		Percent:          float64(pct) / 100.0,
		BytesTransferred: bytes,
		Speed:            speed,
		ETA:              eta,
		FilesTransferred: filesTransferred,
		TotalFiles:       totalFiles,
	}
}
