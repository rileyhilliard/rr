package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRunIsExclusive(t *testing.T) {
	tasks := map[string]TaskConfig{
		"plain":  {Run: "true"},
		"bench":  {Run: "true", Exclusive: true},
		"direct": {Run: "true", Depends: []DependencyItem{{Task: "plain"}, {Task: "bench"}}},
		// Reaches bench through a group whose member has a group of its own.
		"inner":  {Depends: []DependencyItem{{Parallel: []string{"plain", "bench"}}}},
		"nested": {Run: "true", Depends: []DependencyItem{{Task: "plain"}, {Parallel: []string{"plain", "inner"}}}},
		"shared": {Run: "true", Depends: []DependencyItem{{Task: "plain"}, {Parallel: []string{"plain"}}}},
	}
	tests := []struct {
		name string
		task string
		want bool
	}{
		{"a task that says nothing", "plain", false},
		{"the task itself", "bench", true},
		{"a dependency", "direct", true},
		{"a group inside a dependency's group", "nested", true},
		{"dependencies that all share", "shared", false},
		{"no such task", "typo", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, RunIsExclusive(tasks, tt.task))
		})
	}
}

// A parallel task's exclusive goes down to everything in it, and nothing goes
// up or sideways.
func TestFlattenSubtasks_Exclusive(t *testing.T) {
	tasks := map[string]TaskConfig{
		"all":    {Parallel: []string{"unit", "heavy", "unit", "bench", "after"}},
		"unit":   {Run: "true"},
		"heavy":  {Parallel: []string{"deeper"}, Exclusive: true},
		"deeper": {Parallel: []string{"unit"}},
		"bench":  {Run: "true", Exclusive: true},
		"after":  {Run: "true", Depends: []DependencyItem{{Task: "bench"}}},
	}

	got, err := FlattenSubtasks("all", tasks)
	require.NoError(t, err)
	assert.Equal(t, []Subtask{
		{Name: "unit"},
		{Name: "unit", Exclusive: true}, // through heavy and deeper
		{Name: "unit"},
		{Name: "bench", Exclusive: true},
		{Name: "after", Exclusive: true},
	}, got)

	got, err = FlattenSubtasks("heavy", tasks)
	require.NoError(t, err)
	assert.Equal(t, []Subtask{{Name: "unit", Exclusive: true}}, got)
}
