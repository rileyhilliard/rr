package config

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/errors"
)

func TestTaskExclusive_IsTrueOrFalse(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		want    bool
		wantErr string
	}{
		{name: "true", value: "true", want: true},
		{name: "false", value: "false"},
		{name: "quoted", value: `"true"`, want: true},
		{name: "no value", value: "null"},
		{name: "a number of slots", value: "2", wantErr: "'tasks[bench]' exclusive is 2, but it needs to be true or false"},
		{name: "one", value: "1", wantErr: "exclusive is 1,"},
		{name: "zero", value: "0", wantErr: "exclusive is 0,"},
		{name: "a fraction", value: "0.5", wantErr: "exclusive is 0.5,"},
		{name: "another word", value: "always", wantErr: `exclusive is "always",`},
		{name: "empty", value: `""`, wantErr: `exclusive is "",`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), ".rr.yaml")
			yaml := "version: 1\ntasks:\n  bench:\n    run: \"true\"\n    exclusive: " + tt.value + "\n"
			require.NoError(t, os.WriteFile(path, []byte(yaml), 0o644))
			cfg, err := Load(path)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.True(t, errors.IsCode(err, errors.ErrConfig), "got %v", err)
				assert.Contains(t, err.Error(), tt.wantErr)
				assert.Contains(t, err.Error(), "In "+path+", set exclusive to true or false, or remove it.")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, cfg.Tasks["bench"].Exclusive)
		})
	}
}

// exclusive_with_args only takes something back from exclusive, so it needs that.
func TestTaskExclusiveWithArgs(t *testing.T) {
	tests := []struct {
		name    string
		yaml    string
		want    bool // it shares a host when it's given args
		wantErr string
	}{
		{name: "left out", yaml: "exclusive: true"},
		{name: "true", yaml: "exclusive: true, exclusive_with_args: true"},
		{name: "false", yaml: "exclusive: true, exclusive_with_args: false", want: true},
		{name: "not exclusive at all", yaml: "exclusive_with_args: false", wantErr: "task 'bench' has exclusive_with_args but isn't exclusive"},
		{name: "exclusive is false", yaml: "exclusive: false, exclusive_with_args: true", wantErr: "Add exclusive: true, or remove exclusive_with_args."},
		{name: "a word", yaml: "exclusive: true, exclusive_with_args: never", wantErr: `exclusive_with_args is "never", but it needs to be true or false`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), ".rr.yaml")
			require.NoError(t, os.WriteFile(path, []byte("version: 1\ntasks:\n  bench: {run: \"true\", "+tt.yaml+"}\n"), 0o644))
			cfg, err := Load(path)
			if err == nil {
				err = Validate(cfg)
			}
			if tt.wantErr != "" {
				require.True(t, errors.IsCode(err, errors.ErrConfig), "got %v", err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			bench := cfg.Tasks["bench"]
			assert.Equal(t, tt.want, bench.SharesWithArgs())
		})
	}
}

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

// A dependency that the run skips doesn't count.
func TestPartialRunIsExclusive(t *testing.T) {
	tasks := map[string]TaskConfig{
		"plain":      {Run: "true"},
		"build":      {Run: "true"},
		"bench":      {Run: "true", Exclusive: true, Depends: []DependencyItem{{Task: "build"}}},
		"stepped":    {Steps: []TaskStep{{Run: "true"}}, Exclusive: true, Depends: []DependencyItem{{Task: "build"}}},
		"group":      {Exclusive: true, Depends: []DependencyItem{{Parallel: []string{"plain", "build"}}}},
		"benchFirst": {Run: "true", Depends: []DependencyItem{{Task: "bench"}, {Task: "plain"}}},
		"stepsFirst": {Run: "true", Depends: []DependencyItem{{Task: "stepped"}, {Task: "plain"}}},
		"groupFirst": {Run: "true", Depends: []DependencyItem{{Task: "group"}}},
	}
	tests := []struct {
		name string
		task string
		runs []string
		want bool
	}{
		{"it runs", "benchFirst", []string{"bench", "plain", "benchFirst"}, true},
		{"it's skipped", "benchFirst", []string{"plain", "benchFirst"}, false},
		{"it's skipped, and its dependency runs for another task", "benchFirst", []string{"build", "benchFirst"}, false},
		{"its steps are skipped, and its dependency isn't", "stepsFirst", []string{"build", "stepsFirst"}, false},
		{"part of an exclusive group runs", "groupFirst", []string{"build", "groupFirst"}, true},
		{"nothing of an exclusive group runs", "groupFirst", []string{"groupFirst"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, PartialRunIsExclusive(tasks, tt.task, func(name string) bool { return slices.Contains(tt.runs, name) }))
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
		{Name: "unit", Exclusive: true, ExclusiveWithArgs: true}, // through heavy and deeper
		{Name: "unit"},
		{Name: "bench", Exclusive: true, ExclusiveWithArgs: true},
		{Name: "after", Exclusive: true},
	}, got)

	got, err = FlattenSubtasks("heavy", tasks)
	require.NoError(t, err)
	assert.Equal(t, []Subtask{{Name: "unit", Exclusive: true, ExclusiveWithArgs: true}}, got)
}
