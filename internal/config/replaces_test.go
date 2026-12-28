package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func loadTasks(t *testing.T, tasks string) *Config {
	t.Helper()
	t.Cleanup(resetProjectCache)
	path := filepath.Join(t.TempDir(), ConfigFileName)
	require.NoError(t, os.WriteFile(path, []byte("version: 1\ntasks:\n"+tasks), 0o600))
	cfg, err := Load(path)
	require.NoError(t, err)
	return cfg
}

func TestReplaces_BothForms(t *testing.T) {
	cfg := loadTasks(t, `
  test:
    run: vitest run
    replaces:
      - vitest run
      - {command: npx jest, in: apps/web}
`)

	assert.Empty(t, cfg.Warnings)
	require.NoError(t, Validate(cfg))
	assert.Equal(t, []ReplacedCommand{
		{Command: "vitest run"},
		{Command: "npx jest", In: "apps/web"},
	}, cfg.Tasks["test"].Replaces)
}

func TestReplaces_Validation(t *testing.T) {
	tests := []struct {
		name    string
		tasks   string
		wantErr string // empty when valid
	}{
		{name: "same command in different directories", tasks: `
  api: {run: vitest run, replaces: [{command: vitest, in: apps/api}]}
  web: {run: vitest run, replaces: [{command: vitest, in: apps/web}]}`},
		{name: "a longer command than another task's", tasks: `
  e2e: {run: npx playwright test, replaces: [playwright test]}
  all: {run: npm test, replaces: [playwright]}`},
		{name: "same command twice", tasks: `
  a: {run: go test ./..., replaces: [go test]}
  b: {run: go test ./..., replaces: ["go  test"]}`,
			wantErr: "tasks 'a' and 'b' both replace 'go  test'"},
		{name: "same command in one directory written two ways", tasks: `
  a: {run: vitest, replaces: [{command: vitest, in: apps/web}]}
  b: {run: vitest, replaces: [{command: vitest, in: ./apps/web/}]}`,
			wantErr: "tasks 'a' and 'b' both replace 'vitest'"},
		{name: "empty", tasks: `
  a: {run: vitest, replaces: [" "]}`,
			wantErr: "task 'a' has an empty command in 'replaces'"},
		{name: "more than one command", tasks: `
  a: {run: vitest, replaces: [cd web && vitest]}`,
			wantErr: "task 'a' replaces 'cd web && vitest', which is more than one command"},
		{name: "rr itself", tasks: `
  a: {run: vitest, replaces: [rr test]}`,
			wantErr: "which already runs through rr"},
		{name: "options of the tests' own program", tasks: `
  a: {run: node --test, replaces: [node --test, python -m pytest, npx vitest run]}`},
		{name: "a variable in front", tasks: `
  a: {run: vitest, replaces: [NODE_ENV=test vitest]}`,
			wantErr: "so this never matches"},
		{name: "a runner's option in front", tasks: `
  a: {run: vitest, replaces: [npx -y vitest]}`,
			wantErr: "so this never matches"},
		{name: "a variable env sets", tasks: `
  a: {run: vitest, replaces: [env CI=1 vitest]}`,
			wantErr: "so this never matches"},
		{name: "a time limit in front", tasks: `
  a: {run: vitest, replaces: [timeout 60 vitest run]}`,
			wantErr: "so this never matches"},
		{name: "npm's own options, which count as typed", tasks: `
  a: {run: npm test, replaces: [npm -w web test, npm --prefix apps/web test, npm --silent test]}`},
		{name: "outside the project", tasks: `
  a: {run: vitest, replaces: [{command: vitest, in: apps/../../other}]}`,
			wantErr: "'in' has to be a directory inside the project"},
		{name: "absolute directory", tasks: `
  a: {run: vitest, replaces: [{command: vitest, in: /srv/web}]}`,
			wantErr: "'in' has to be a directory inside the project"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := Validate(loadTasks(t, tt.tasks))
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			assert.ErrorContains(t, err, tt.wantErr)
		})
	}
}
