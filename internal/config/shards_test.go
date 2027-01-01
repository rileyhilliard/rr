package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestShardRun(t *testing.T) {
	tests := []struct {
		name string
		run  string
		args []string
		want string
	}{
		{"flag goes at the end of a plain command", "vitest run", nil, "vitest run --shard=2/4"},
		{"flag goes where the args go", "npm test -- {args} | tee out", nil, "npm test --  --shard=2/4 | tee out"},
		{"the default stays", "bun test {args:-src}", nil, "bun test src --shard=2/4"},
		{"args replace the default, not the flag", "bun test {args:-src}", []string{"a b"}, "bun test 'a b' --shard=2/4"},
		{"a command can place the shard itself", "pytest --splits {shards} --group {shard} {args:-tests}", nil, "pytest --splits 4 --group 2 tests"},
		{"an escaped placeholder isn't a place for args", "echo {{args}}", nil, "echo {args} --shard=2/4"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, _ := ExpandArgs(ShardRun(tt.run, 2, 4), tt.args)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestSingleRun(t *testing.T) {
	split := &TaskConfig{Run: "pytest --splits {shards} --group {shard}", Shards: 4}
	assert.Equal(t, "pytest --splits 1 --group 1", split.SingleRun())

	unsharded := &TaskConfig{Run: "echo {shard}"}
	assert.Equal(t, "echo {shard}", unsharded.SingleRun(), "{shard} means nothing on a task without shards")
}

func TestShardPull(t *testing.T) {
	items := []PullItem{{Src: "report-{shard}.xml", Dest: "reports/{shard}-of-{shards}"}, {Src: "coverage/"}}

	assert.Equal(t, []PullItem{{Src: "report-2.xml", Dest: "reports/2-of-4"}, {Src: "coverage/"}}, ShardPull(items, 2, 4))
	assert.Equal(t, "report-{shard}.xml", items[0].Src, "the task's own items stay as they are, for the next shard")
}

func TestSinglePull(t *testing.T) {
	items := []PullItem{{Src: "report-{shard}.xml", Dest: "of-{shards}"}}

	split := &TaskConfig{Shards: 4, Pull: items}
	assert.Equal(t, []PullItem{{Src: "report-1.xml", Dest: "of-1"}}, split.SinglePull())

	unsharded := &TaskConfig{Pull: items}
	assert.Equal(t, items, unsharded.SinglePull(), "{shard} means nothing on a task without shards")
}

func TestValidateShards(t *testing.T) {
	tests := []struct {
		name    string
		task    TaskConfig
		wantErr string
	}{
		{name: "run", task: TaskConfig{Run: "vitest run", Shards: 4}},
		{name: "split with args", task: TaskConfig{Run: "vitest run", Shards: 2, ShardWithArgs: true}},
		{name: "split with args without shards", task: TaskConfig{Run: "vitest run", ShardWithArgs: true}, wantErr: "Add shards: N"},
		{name: "split with args with one shard", task: TaskConfig{Run: "vitest run", Shards: 1, ShardWithArgs: true}, wantErr: "Add shards: N"},
		{name: "one shard", task: TaskConfig{Run: "vitest run", Shards: 1}},
		{name: "compound with a place for args", task: TaskConfig{Run: "cd web && vitest run {args}", Shards: 4}},
		{name: "compound that places the shard", task: TaskConfig{Run: "cd web && pytest --group {shard}", Shards: 4}},
		{name: "npm script that gets the shard", task: TaskConfig{Run: "cd web && npm test -- {args}", Shards: 4}},
		{name: "npm script that gets the shard and another npm word", task: TaskConfig{Run: "npm test -- --config=.npmrc src/npm {args}", Shards: 4}},
		{name: "npm script that gets the shard as two words", task: TaskConfig{Run: "npm test -- --shard {shard}/{shards}", Shards: 4}},
		{name: "npm script named after the shard, without npm output", task: TaskConfig{Run: "npm run --silent test:{shard}", Shards: 4}},
		{name: "npm would keep an option in front of the shard", task: TaskConfig{Run: "npm test --shard {shard}/{shards}", Shards: 4}, wantErr: "npm test -- {args}"},
		{name: "npm script named after the shard", task: TaskConfig{Run: "npm run test:{shard}", Shards: 4}},
		{name: "npm setup before the tests", task: TaskConfig{Run: "npm ci && npx vitest run {args}", Shards: 4}},
		{name: "npm would keep the shard", task: TaskConfig{Run: "npm test", Shards: 4}, wantErr: "npm test -- {args}"},
		{name: "npm would keep the shard put where args go", task: TaskConfig{Run: "cd web && npm run test {args}", Shards: 4}, wantErr: "npm test -- {args}"},
		{name: "npm would keep an option with the shard", task: TaskConfig{Run: "npm test --part={shard}/{shards}", Shards: 4}, wantErr: "npm test -- {args}"},
		{name: "negative", task: TaskConfig{Run: "vitest run", Shards: -1}, wantErr: "1 or more"},
		{name: "steps", task: TaskConfig{Steps: []TaskStep{{Run: "a"}}, Shards: 2}, wantErr: "no 'run'"},
		{name: "parallel", task: TaskConfig{Parallel: []string{"a"}, Shards: 2}, wantErr: "no 'run'"},
		{name: "depends", task: TaskConfig{Run: "a", Depends: []DependencyItem{{Task: "b"}}, Shards: 2}, wantErr: "both 'shards' and 'depends'"},
		{name: "compound with nowhere to put it", task: TaskConfig{Run: "cd web && vitest run", Shards: 4}, wantErr: "{args}"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := Validate(&Config{Version: 1, Tasks: map[string]TaskConfig{"t": tt.task, "b": {Run: "b"}}})
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}
