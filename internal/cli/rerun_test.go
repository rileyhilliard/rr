package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/output"
)

func TestRerunFiles(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(root, "src"), 0o755))
	for _, file := range []string{"src/a.test.ts", "src/b.test.ts", "src/a team's.py"} {
		require.NoError(t, os.WriteFile(filepath.Join(root, file), nil, 0o600))
	}
	for _, tt := range []struct{ run, file, want string }{
		{"vitest run", "src/a.test.ts", "rr test src/a.test.ts"},
		{"npx jest --runInBand", "src/a.test.ts", "rr test src/a.test.ts"},
		{"bun test", "src/a.test.ts", "rr test src/a.test.ts"},
		{"uv run pytest {args:-tests} -q", "src/a team's.py", `rr test 'src/a team'\''s.py'`},
		{"npx playwright test", "src/a.test.ts", "rr test src/a.test.ts"},
		{"vitest run {args} | tail", "src/a.test.ts", ""},
		{"cd src && vitest run", "src/a.test.ts", ""},
		{"vitest run; true", "src/a.test.ts", ""},
		{"vitest run\ntrue", "src/a.test.ts", ""},
		{"go test", "src/a.test.ts", ""},
		{"vitest --root src", "src/a.test.ts", ""},
		{"vitest run src", "src/a.test.ts", ""},
		{`vitest run "{args}"`, "src/a.test.ts", ""},
		{"vitest -t {args}", "src/a.test.ts", ""},
		{"vitest run", "a.test.ts", ""},
		{"vitest run", "../src/a.test.ts", ""},
		{"vitest run", filepath.Join(root, "src", "a.test.ts"), ""},
	} {
		t.Run(tt.run+" "+tt.file, func(t *testing.T) {
			got := rerunCommand("test", &config.TaskConfig{Run: tt.run}, tt.run, root, []output.TestFailure{{File: tt.file}})
			assert.Equal(t, tt.want, got)
		})
	}
	failures := []output.TestFailure{{File: "src/b.test.ts"}, {File: "src/a.test.ts"}, {File: "src/b.test.ts", Line: 5}}
	task := &config.TaskConfig{Run: "vitest run"}
	assert.Equal(t, "rr test src/b.test.ts src/a.test.ts", rerunCommand("test", task, task.Run, root, failures))
	split := &config.TaskConfig{Run: "vitest run", Shards: 4, ShardWithArgs: true}
	assert.Equal(t, "rr test --shards 1 src/b.test.ts", rerunCommand("test", split, "vitest run --shard=1/4", root, failures[:1]))
	assert.Empty(t, rerunCommand("test", task, "vitest run --root=src", root, failures))
	assert.Empty(t, rerunCommand("test", task, task.Run, root, append(failures, output.TestFailure{})))
	t.Chdir(filepath.Join(root, "src"))
	assert.Empty(t, rerunCommand("test", task, task.Run, root, failures))
}

func TestRerunFileLimit(t *testing.T) {
	root := t.TempDir()
	task := &config.TaskConfig{Run: "pytest"}
	var failures []output.TestFailure
	for i := range 11 {
		file := fmt.Sprintf("test_%d.py", i)
		require.NoError(t, os.WriteFile(filepath.Join(root, file), nil, 0o600))
		failures = append(failures, output.TestFailure{File: file})
	}
	assert.Len(t, strings.Fields(rerunCommand("test", task, task.Run, root, failures[:10])), 12)
	assert.Empty(t, rerunCommand("test", task, task.Run, root, failures))
}

func TestRerunUsesConfiguredTask(t *testing.T) {
	shardedProject(t, "[dev]", `  unit:
    run: ./pytest
    shards: 2
  api:
    run: ./pytest
  group:
    parallel: [api]
  groupsteps:
    parallel: [steps]
  steps:
    steps:
      - run: ./pytest
`)
	require.NoError(t, os.WriteFile("test_api.py", nil, 0o600))
	script := "#!/bin/sh\ncat <<'END'\n" + string(pytestFailureOutput("test_api", "test_api.py", 9, "bad")) + "\nEND\nexit 1\n"
	require.NoError(t, os.WriteFile("pytest", []byte(script), 0o700))
	for _, tt := range []struct {
		name  string
		run   func() (int, error)
		count int
		want  string
	}{
		{"single", func() (int, error) { return RunTask(TaskOptions{TaskName: "api"}) }, 0, "rr api test_api.py"},
		{"ad hoc", func() (int, error) { return Run(RunOptions{Command: "./pytest"}) }, 0, ""},
		{"steps", func() (int, error) { return RunParallelTask(ParallelTaskOptions{TaskName: "groupsteps"}) }, 1, ""},
		{"sharded", func() (int, error) { return RunParallelTask(ParallelTaskOptions{TaskName: "unit", Shards: 2}) }, 2, "rr unit test_api.py"},
		{"group", func() (int, error) { return RunParallelTask(ParallelTaskOptions{TaskName: "group"}) }, 1, "rr api test_api.py"},
		{"repeat", func() (int, error) { return runTaskRepeated("api", nil, 2, "", "", false) }, 2, "rr api test_api.py"},
		{"repeat ad hoc", func() (int, error) { return runRepeated("./pytest", 2, "", "", false, "") }, 2, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var code int
			var err error
			_, stderr := runCaptured(t, func() { code, err = tt.run() })
			require.NoError(t, err, stderr)
			require.Equal(t, 1, code, stderr)
			details := resultEvent(t, parseEvents(t, stderr)).Details
			failures, ok := details["failures"].([]interface{})
			require.True(t, ok, stderr)
			if tt.count == 0 {
				require.Len(t, failures, 1)
				if tt.want == "" {
					assert.NotContains(t, details, "rerun")
				} else {
					assert.Equal(t, tt.want, details["rerun"])
				}
				return
			}
			require.Len(t, failures, tt.count)
			for _, entry := range failures {
				failure := entry.(map[string]interface{})
				require.Len(t, failure["tests"], 1)
				if tt.want == "" {
					assert.NotContains(t, failure, "rerun")
				} else {
					assert.Equal(t, tt.want, failure["rerun"])
				}
			}
		})
	}
}
