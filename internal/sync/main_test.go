package sync

import (
	"os"
	"strings"
	"testing"
)

// TestMain clears the GIT_* variables a git hook exports (lefthook's
// pre-push runs go test). Inherited, they point the clones tests create, and
// the clone ID rr saves in one, at this repo.
func TestMain(m *testing.M) {
	for _, kv := range os.Environ() {
		if key, _, _ := strings.Cut(kv, "="); strings.HasPrefix(key, "GIT_") {
			_ = os.Unsetenv(key)
		}
	}
	os.Exit(m.Run())
}
