---
title: Claude Code plugin
description: Teach Claude Code and Codex to run tests through rr, with the rr plugin and the rr hook command.
group: guides
order: 10
---

# Claude Code Plugin

The rr plugin teaches [Claude Code](https://claude.ai/code) how to use the rr CLI, including commands, configuration, and troubleshooting.

## Install

```bash
/plugin marketplace add https://github.com/rileyhilliard/rr
/plugin install rr@rr
```

## What It Does

Once installed, Claude understands:

- **Commands**: `rr run`, `rr exec`, `rr sync`, `rr doctor`, `rr monitor`, and all subcommands
- **Two-config system**: Global hosts at `~/.rr/config.yaml`, project settings at `.rr.yaml`
- **Structured output**: Reading the JSON phase and result events rr writes to stderr by default, including test summaries, failures, and error codes
- **Task arguments**: `--` before flag-like args, `{args}` placeholders, and `forward_args` for parallel tasks
- **Workflows**: Initial setup, daily development, multi-host load balancing
- **Troubleshooting**: Connection issues, slow syncs, stuck locks

## Usage

### Guided Setup

Ask Claude to set up rr for your project. It runs `rr setup` from the project root, which:

1. Detects the stack (`go.mod`, `package.json`, `pyproject.toml`, `Cargo.toml`, `Makefile`) and writes a `.rr.yaml` with matching `require:` and `tasks:` when the project has none
2. Reports the configured hosts and the remaining steps in order: adding hosts (remote machines, or this machine as a local host), checking SSH, testing execution, checking the tools each host needs, splitting the test suite, pointing coding agents to rr
3. Prints a guide for each step and its common failures

The guide ships in the rr binary, so Claude only reads it when it runs `rr setup`. You can run `rr setup --pretty` yourself for the same report.

### General Help

The rr skill activates automatically when you ask about remote development, running commands on remote machines, or mention rr.

**Examples:**

```
Run the tests on my remote machine
Why is rr failing to connect?
Add a new host to my rr config
```

## Send local test commands to rr

An agent that knows about rr still types `npx vitest run` or `go test ./...` out of habit, and the tests run on your machine. `rr hook` catches that: it runs before each shell command, and when a task covers the command it stops the agent and names the rr command to use, with the same arguments. It works with Claude Code and Codex, and doesn't need the plugin.

1. List the commands each task stands in for in `.rr.yaml`:

   ```yaml
   tasks:
     test:
       run: npx vitest run {args}
       replaces: [vitest run, npm test]
   ```

   [Commands a task replaces](configuration.md#commands-a-task-replaces) has the matching rules.

2. Add the hook to `.claude/settings.json` for Claude Code, and the same to `.codex/hooks.json` for Codex:

   ```json
   {
     "hooks": {
       "PreToolUse": [
         {
           "matcher": "Bash",
           "hooks": [{ "type": "command", "command": "rr hook", "timeout": 10 }]
         }
       ]
     }
   }
   ```

3. Try it without an agent. This prints the rr command and exits 2:

   ```bash
   echo '{"tool_name":"Bash","tool_input":{"command":"npx vitest run"}}' | rr hook
   ```

The agent can still run something locally by putting `RR_LOCAL=1` in front, which the message tells it. That covers the command and the rest of its line. Commands no task covers aren't affected, and neither is anything `rr hook` can't read. It also lets everything run when `CI` is set or the project has no host to run on. If you commit the hook and a teammate doesn't have rr installed, their agent shows a hook error but runs the command. To avoid the error, use `if command -v rr >/dev/null; then rr hook; fi` as the command.

## Let several agents share a host

A host takes one run at a time by default, so agents that test at once wait in line for it. If a run leaves most of the machine idle, set `slots` on the host in `~/.rr/config.yaml`, and that many runs can use it together. Give each agent its own git worktree, because two runs from the same checkout still take turns.

Runs on one host share its ports, databases, CPU and memory. Ask Claude to check your tasks for that first. The skill has the steps, and [Running several things on one host](configuration.md#running-several-things-on-one-host) explains them.

## Plugin Structure

```
.claude-plugin/
├── marketplace.json
└── plugin.json
plugins/rr/
└── skills/
    └── rr/
        ├── SKILL.md    # rr knowledge - auto-invoked when relevant
        └── reference/  # config, commands, tasks, requirements, JSON output, troubleshooting
```

- **Skills** (`rr`): Context Claude uses automatically when working with rr. Setup guidance lives in `rr setup`, not the plugin.

## Alternative Installation

### Personal installation (without plugin)

Copy to your Claude config directory:

```bash
cp -r /path/to/rr/plugins/rr/skills/* ~/.claude/skills/
```

## What Claude Learns

| Topic | Coverage |
|-------|----------|
| Commands | All CLI commands with flags and examples |
| Configuration | Global vs project config, all fields, variable expansion |
| Host management | Adding, removing, listing hosts, including this machine as a local host |
| Sync | Exclude/preserve patterns, rsync flags |
| Locking | How distributed locks work, sharing a host with `slots`, seeing who holds a host, unlocking stuck locks |
| Tasks | Defining and running named tasks, passing args, parallel and sharded tasks, dependencies |
| Output | JSON events, result details, error codes, exit codes |
| Load balancing | Multi-host setup, failover behavior |
| Troubleshooting | Common issues and fixes |

## Updating

```bash
/plugin update rr@rr
```

## Uninstalling

```bash
/plugin uninstall rr@rr
```
