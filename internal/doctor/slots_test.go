package doctor

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
)

func hostWithSlots(slots int) config.Host {
	return config.Host{SSH: []string{"mini"}, Dir: "/srv/rr/proj", Slots: &slots}
}

func TestSlotsCheck(t *testing.T) {
	hosts := map[string]config.Host{
		"mini":  hostWithSlots(4),
		"alpha": hostWithSlots(2),
		"one":   hostWithSlots(1),
		"plain": {SSH: []string{"plain"}},
	}
	for _, tt := range []struct {
		name    string
		locking bool
		want    CheckResult
	}{
		{"locking on", true, CheckResult{
			Name: "host_slots", Status: StatusPass, Message: "alpha has slots: 2, mini has slots: 4",
		}},
		{"locking off", false, CheckResult{
			Name: "host_slots", Status: StatusWarn,
			Message:    "alpha has slots: 2, mini has slots: 4, but lock.enabled: false turns slots off",
			Suggestion: "Without the lock, any number of runs start at once and each gets RR_SLOT=0. Set lock.enabled: true in .rr.yaml, or remove slots from ~/.rr/config.yaml.",
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			checks := NewSlotsChecks(hosts, config.LockConfig{Enabled: tt.locking})
			require.Len(t, checks, 1)
			assert.Equal(t, tt.want, checks[0].Run())
		})
	}
}

func TestNewSlotsChecks_NothingToCheckWithoutSlots(t *testing.T) {
	hosts := map[string]config.Host{"one": hostWithSlots(1), "plain": {SSH: []string{"plain"}}}
	assert.Empty(t, NewSlotsChecks(hosts, config.LockConfig{Enabled: false}))
}

// enterLinkedWorktree moves the test into a linked worktree of a new project that
// has worktree isolation turned off.
func enterLinkedWorktree(t *testing.T) {
	t.Helper()
	// Git hooks set these, and they'd point git at the repository under test.
	for _, kv := range os.Environ() {
		if name, _, _ := strings.Cut(kv, "="); strings.HasPrefix(name, "GIT_") {
			t.Setenv(name, "") // restores it after the test
			require.NoError(t, os.Unsetenv(name))
		}
	}
	repo := filepath.Join(t.TempDir(), "repo")
	require.NoError(t, os.MkdirAll(repo, 0o755))
	t.Chdir(repo)
	for _, args := range []string{
		"init -q",
		"-c user.name=test -c user.email=test@test -c commit.gpgsign=false commit -q --allow-empty -m init",
		"worktree add -q ../repo-fix",
	} {
		out, err := exec.Command("git", strings.Fields(args)...).CombinedOutput()
		require.NoError(t, err, "git %s: %s", args, out)
	}
	t.Chdir(filepath.Join(repo, "..", "repo-fix"))
	require.NoError(t, os.WriteFile(".rr.yaml", []byte("version: 1\nsync:\n  worktree_isolation: false\n"), 0o644))
	path, err := config.Find("")
	require.NoError(t, err)
	t.Cleanup(func() { config.SetWorktreeIsolation(true) })
	_, err = config.Load(path)
	require.NoError(t, err)
}

// Worktrees that share a directory can't share slots either, which the warning
// about that says for the hosts where it matters.
func TestWorktreeMappingCheck_SharedDirectoryAndSlots(t *testing.T) {
	enterLinkedWorktree(t)
	local := hostWithSlots(4)
	local.Local = true
	own := hostWithSlots(4)
	own.Dir = "/srv/rr/proj@repo-fix"
	const slotsAdvice = "can't share the slots of"

	for _, tt := range []struct {
		name   string
		hosts  map[string]config.Host
		status CheckStatus
		slots  string // the hosts named in the advice
	}{
		{"slots on a shared directory", map[string]config.Host{"mini": hostWithSlots(4), "alpha": hostWithSlots(2), "one": hostWithSlots(1)}, StatusWarn, "alpha, mini, they"},
		{"no slots", map[string]config.Host{"one": hostWithSlots(1)}, StatusWarn, ""},
		{"slots only where each tree has its own directory", map[string]config.Host{"one": hostWithSlots(1), "own": own, "dev": local}, StatusWarn, ""},
		{"own directories", map[string]config.Host{"own": own}, StatusPass, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			result := (&WorktreeMappingCheck{Hosts: tt.hosts}).Run()

			require.Equal(t, tt.status, result.Status, result.Message)
			if tt.status == StatusWarn {
				assert.Contains(t, result.Suggestion, "sync.worktree_isolation: false")
			}
			if tt.slots == "" {
				assert.NotContains(t, result.Suggestion, slotsAdvice)
				return
			}
			assert.Contains(t, result.Suggestion, slotsAdvice+" "+tt.slots)
			assert.Contains(t, result.Suggestion, "turn isolation on")
		})
	}
}
