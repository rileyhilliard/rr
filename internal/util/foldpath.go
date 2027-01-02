package util

import (
	"strings"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

// FoldPath is a path on a host for comparing it with another one. Two names that some
// disk takes for the same are the same here: App and app, or é as one character and as
// an e with an accent. Often the configured spelling is all there is to go by, because
// nothing exists there yet. On a disk that tells them apart, two runs then take turns
// without need, which does no harm.
func FoldPath(path string) string {
	// Upper case first, because Fold leaves small Cherokee letters alone.
	folded := cases.Fold().String(strings.ToUpper(norm.NFKD.String(path)))
	return norm.NFKD.String(folded)
}
