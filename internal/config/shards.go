package config

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/util"
)

// A task with `shards: N` runs its whole suite as N commands, each told which
// part to run. By default rr tells the test runner with --shard=i/N, which
// Vitest, Jest, Playwright and Bun understand. A run command that contains
// {shard} or {shards} says it its own way, for example pytest-split's
// `--splits {shards} --group {shard}`. Both also work in `pull:`.

// shardPlaceholderRe matches {shard} (this shard's number, from 1) and
// {shards} (how many there are).
var shardPlaceholderRe = regexp.MustCompile(`\{shards?\}`)

// npmOwnArgsRe matches an npm command and all that follows it, in text that ends
// among its arguments.
var npmOwnArgsRe = regexp.MustCompile(`(?:^|[\s;&|(])npm\s(?:[^;&|\n]*\s)?$`)

// npmDropsShard reports whether npm would keep the shard option for itself, as
// it does with every option in front of a "--". The script then never sees it,
// and each shard runs the whole suite and passes.
func npmDropsShard(run string) bool {
	place := run + " "
	if at := shardPlaceholderRe.FindStringIndex(run); at != nil {
		option := strings.LastIndexAny(run[:at[0]], " \t") + 1
		words := strings.Fields(run[:option])
		isValue := option == at[0] && len(words) > 0 && strings.HasPrefix(words[len(words)-1], "-") // --shard {shard}
		if !strings.HasPrefix(run[option:], "-") && !isValue {
			return false // part of a script's name, or an argument npm passes on
		}
		place = run[:option]
	} else if at := argsPlaceholderRe.FindStringIndex(run); at != nil {
		place = run[:at[0]]
	}
	npm := npmOwnArgsRe.FindString(place)
	return npm != "" && !strings.Contains(npm, " -- ")
}

// IsShardedTask reports whether a run of the whole task is split into shards.
func IsShardedTask(task *TaskConfig) bool {
	return task != nil && task.Shards > 1
}

// ShardTaskName names one shard of a task. The count is part of the name, so
// timings recorded for a shard aren't reused after the count changes.
func ShardTaskName(name string, shard, shards int) string {
	return fmt.Sprintf("%s-%d-of-%d", name, shard, shards)
}

// ShardRun returns the run command for one shard. Its {args} placeholders are
// still in place, so args are applied to it as to any run command.
func ShardRun(run string, shard, shards int) string {
	if shardPlaceholderRe.MatchString(run) {
		return fillShard(run, shard, shards)
	}
	flag := fmt.Sprintf("--shard=%d/%d", shard, shards)
	placed := false
	withFlag := argsPlaceholderRe.ReplaceAllStringFunc(run, func(m string) string {
		if m == "{{args}}" {
			return m
		}
		placed = true
		return m + " " + flag
	})
	if placed {
		return withFlag
	}
	return run + " " + flag
}

// SingleRun returns the task's run command for running it whole, as one
// command. On a task with `shards:`, {shard} and {shards} become 1.
func (t *TaskConfig) SingleRun() string {
	if t.Shards < 1 {
		return t.Run
	}
	return fillShard(t.Run, 1, 1)
}

// ShardPull returns a task's pull items for one shard, with {shard} and
// {shards} filled in, so each shard can have files of its own.
func ShardPull(items []PullItem, shard, shards int) []PullItem {
	filled := slices.Clone(items)
	for i, item := range filled {
		filled[i].Src = fillShard(item.Src, shard, shards)
		filled[i].Dest = fillShard(item.Dest, shard, shards)
	}
	return filled
}

// SinglePull returns the task's pull items for running it whole, filled in as
// SingleRun does for the command.
func (t *TaskConfig) SinglePull() []PullItem {
	if t.Shards < 1 {
		return t.Pull
	}
	return ShardPull(t.Pull, 1, 1)
}

func fillShard(text string, shard, shards int) string {
	return shardPlaceholderRe.ReplaceAllStringFunc(text, func(m string) string {
		if m == "{shards}" {
			return strconv.Itoa(shards)
		}
		return strconv.Itoa(shard)
	})
}

// validateShards checks a task's `shards:` and that its command has a place
// for the shard to go.
func validateShards(name string, task TaskConfig) error {
	if task.ShardWithArgs && !IsShardedTask(&task) {
		return errors.New(errors.ErrConfig, fmt.Sprintf("task '%s' has shard_with_args: true but needs at least two shards", name),
			"Add shards: N with N greater than 1, or remove shard_with_args.")
	}
	if task.Shards == 0 {
		return nil
	}
	if task.Shards < 0 {
		return fmt.Errorf("task '%s' has shards: %d, but it needs to be 1 or more", name, task.Shards)
	}
	if len(task.Parallel) > 0 || len(task.Steps) > 0 || task.Run == "" {
		return fmt.Errorf("task '%s' has 'shards' but no 'run' - only a single run command can be split into shards", name)
	}
	if len(task.Depends) > 0 {
		return fmt.Errorf("task '%s' has both 'shards' and 'depends' - shards run on several hosts, and dependencies run on one. Drop 'depends' or put the setup in the run command", name)
	}
	_, hasArgs := ExpandArgs(task.Run, nil)
	if util.IsCompoundCommand(task.Run) && !hasArgs && !shardPlaceholderRe.MatchString(task.Run) {
		return fmt.Errorf("task '%s' has 'shards' on a compound command, so rr can't tell where --shard goes. Put {args} where the test runner's arguments belong, or {shard} and {shards} where the shard number and count do", name)
	}
	if npmDropsShard(task.Run) {
		return fmt.Errorf("task '%s' has 'shards' and runs '%s', but npm keeps options in front of a '--' for itself, so every shard would run the whole suite. Write it like 'npm test -- {args}'", name, task.Run)
	}
	return nil
}
