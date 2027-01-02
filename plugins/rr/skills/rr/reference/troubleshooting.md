# Troubleshooting

## Quick Diagnostics

```bash
rr doctor           # Full diagnostic (JSON; add --pretty for a readable report)
rr host list        # See configured hosts
rr status           # Check connectivity per SSH alias
```

`rr doctor` exits 1 when a check fails and 0 when there are only warnings. Details are in `data.categories[].results[]`; `data.summary.all_clear` is true only with no failures or warnings. Inside a project it checks only the project's hosts.

## Common Issues

### SSH Connection Fails

**Symptoms:** Timeout, connection refused, auth failed

**Diagnose:**
```bash
# Test manual SSH
ssh <host-alias>

# Check SSH config
grep -A5 "<host-alias>" ~/.ssh/config

# Verbose SSH for details
ssh -vv <host-alias>
```

**Common fixes:**
- Password prompt → needs key-based auth
- Host not found → add to `~/.ssh/config`
- Timeout → host unreachable, try alternative address
- Permission denied → run `ssh-copy-id <host-alias>`
- `SSH_AUTH_FAILED` but `ssh` works → passphrase-protected key not in the agent: `ssh-add ~/.ssh/id_ed25519`
- `SSH_HOST_KEY` → rr checks `~/.ssh/known_hosts` and never prompts; verify the fingerprint, then accept the key once with `ssh -o StrictHostKeyChecking=accept-new <host-alias> exit`
- "Couldn't reach '...' through jump host '...'" → the `ProxyJump` leg failed; the line under it is `ssh`'s own message. Check `ssh <jump-host>`, then that the jump host can reach the target's `HostName`/`Port`

### "didn't answer the last 2 times rr logged in"

The host accepts SSH but no command comes back, usually because it's overloaded or hangs. rr leaves it alone for 30 seconds and then tries again. Use another host until then, and don't retry in a loop. If it keeps happening, someone has to look at the machine: see `docs/troubleshooting.md` for what a login costs.

### "command not found" Errors

**Symptoms:** Tool exists but rr can't find it

**Causes:**
1. PATH not set in non-interactive shell
2. Tool installed in non-standard location
3. Tool requires sourcing (like nvm, pyenv)

**Fixes:**

`rr run` and `rr exec` run commands with `${SHELL:-/bin/bash} -c` after sourcing `~/.bashrc` and `~/.zshrc`. Tools set up in login files (`~/.zprofile`, `~/.bash_profile`, e.g. Homebrew's `shellenv`) or behind an "interactive only" guard in `.bashrc` won't be on PATH. `rr doctor --path` compares login and interactive PATH on each host.

Tasks source neither file and ignore the host's `shell`: set their PATH with `setup_commands` or `env`.

Use a login shell for `rr run` and `rr exec`:
```yaml
# ~/.rr/config.yaml
hosts:
  dev-box:
    shell: "zsh -l -c"
```

Or add `setup_commands` to global config:
```yaml
# ~/.rr/config.yaml
hosts:
  dev-box:
    setup_commands:
      - source ~/.local/bin/env     # uv
      - export PATH="$HOME/.bun/bin:$PATH"
      - source ~/.nvm/nvm.sh        # nvm
```

Or use `require` field to verify tools exist:
```yaml
# .rr.yaml
require: [go, node, python3]
```

### Sync is Slow

**Cause:** Syncing large directories

**Fix:** rr now respects `.gitignore` by default (`respect_gitignore: true`), so most generated directories are already excluded. For additional exclusions, add to `.rr.yaml`:
```yaml
sync:
  exclude:
    - target/          # Rust
    - build/           # Various
    - dist/
    - .next/           # Next.js
    - .turbo/          # Turborepo
```

Default excludes already include `.git`, `.venv`, `node_modules`, `__pycache__/`, `.claude/`, `.cursor/`, `.aider/`, `.copilot/`, and others. A custom `exclude` list replaces the defaults, so include them in yours.

In a linked git worktree the first sync is a full copy, because each worktree gets its own remote dir (`<repo>@<worktree>`).

Test with dry-run:
```bash
rr sync --dry-run
```

### Stuck Lock

**Symptoms:** `LOCK_HELD`, "Lock timeout after 5m0s: the lock on m4-mini: ...", or "All hosts are locked - timed out after 5m0s". The message names the holder (user, pid, command, age).

There's one lock per host, shared across projects, so another project's run on the same host blocks you, unless the host has free `slots`. The holder refreshes the lock every 30 seconds. A lock that stops being refreshed goes stale after `lock.stale` (default 90s) and is reclaimed automatically, after stopping what its run left running on the host. A lock left by a dead rr process on your own machine is reclaimed as soon as its command is gone, except on a `local: true` host whose jobs are still running: a SIGKILLed rr leaves them running, and the lock holds until the last one exits (`pgrep -l -g <pgid>` with a `pgid` under `jobs` in `<lock.dir>/rr.lock/info.json` shows it).

You see the holder before the timeout: a `lock` `waiting` event (one host) or `connect` `waiting` event (several hosts) carries `details.holders` as soon as the wait starts.

**A run waits although the host has unused slots**: `details.reason` of the `waiting` event says why, or `details.hosts[].reason` when the run waits for several hosts. `same_dir` means another run uses the same directory on the host: work in separate git worktrees, with `sync.worktree_isolation` on and `${PROJECT}` in the host's `dir`. `slots_value` means another machine has a different `slots` for this host: set the same number everywhere. `exclusive` means this run asked for the whole host. `line` means a run ahead goes first, often an exclusive one or one of an older rr. Let it wait.

**Tests fail only when another run is on the host** (address in use, missing or foreign rows): the runs share its ports and databases. Put `$RR_SLOT` in the names, see [config.md](config.md#host-slots). If shards lose each other's files, see [tasks.md](tasks.md#hosts-with-slots).

**`LOCK_FAILED`, "Couldn't create the lock directory ..."**: no other run holds the lock, so don't wait or unlock. The host can't create or write it, and the error includes the host's own reason. Fix permissions or disk space there, or set `lock.dir` to another directory.

**`lock_lost: true` on the result, or `LOCK_HELD` with "Another run took over ..." or "This run doesn't hold the lock ..."**: this rr was silent for longer than `lock.stale` (the machine slept, or rr was suspended), so another run took the host and stopped the command. The failure says nothing about the code. Run it again.

**`INTERRUPTED`, exit 130, "Stopped waiting for the lock on ..."**: rr was stopped with Ctrl+C or SIGTERM while waiting. Nothing ran. Don't retry unless the user asks.

**Manual fix** (only when the holder is gone):
```bash
rr ps                  # Who holds each host and who is waiting
rr unlock <hostname>   # Specific host, every run on it
rr unlock <hostname> --slot N  # One run on a host with slots
rr unlock --all        # All project hosts
rr unlock              # Works without a name only if one host is configured
```

### Wrong Remote Directory

**Symptoms:** Files in wrong location, "No such file or directory"

**Check:**
```bash
rr status                        # Shows which remote dir this tree syncs to
rr exec --cwd . "pwd"
cat ~/.rr/config.yaml | grep -A5 "dir:"
```

`rr run`/`rr exec` run in the remote equivalent of your current subdirectory. From `backend/`, `rr run "cat README.md"` reads `backend/README.md`. Use `--cwd .` for the project root. When a relative path fails for this reason, the result event's `details.hint` says so.

**Fix:** Update `dir` in global config:
```yaml
hosts:
  mini:
    dir: ${HOME}/projects/${PROJECT}  # Use variables
```

### Requirements Check Fails

**Symptoms:** "Missing required tools: ..." error (code `DEPENDENCY_MISSING`; `COMMAND_FAILED` on rr binaries older than v0.27.0)

**Options:**
1. Install them: `rr provision` (or `rr provision --yes`)
2. Skip checks: `rr run --skip-requirements "..."` (only `run` and `exec` have this flag)
3. Remove from `require` list

**Check which tools are missing:**
```bash
rr doctor --requirements
```

### Local Fallback Not Working

**Symptoms:** Command fails when no hosts available

`local_fallback` takes `never` (default), `on-unreachable`, or `always` (`true` means `always`, `false` means `never`). `on-unreachable` runs locally only when no host can be reached. `always` also falls back when every host is locked: right away, or after `lock.wait_timeout` when one of the holders was started from this machine. It doesn't while a `local: true` host is busy.

**Check config:**
```yaml
# ~/.rr/config.yaml
defaults:
  local_fallback: on-unreachable
```

Or in project config (overrides global):
```yaml
# .rr.yaml
local_fallback: on-unreachable
```

A local fallback shows up as a `connect` phase event with `"status":"warn"` and `details.reason` (`hosts_unreachable` or `all_hosts_locked`), plus `details.fallback` on the result. A deliberate local run is a normal `connect` `complete` event with `details.reason` of `local_flag` (`--local`) or `local_mode` (`local_fallback` on with no hosts listed). Neither needs any host configured. `host` is `local`, or the local host's name (say `dev`) when the global config has a `local: true` host, since these runs then go through it, lock and all. Branch on `details.reason`, not on `host`.

### "No .rr.yaml in this checkout"

**Symptoms:** `CONFIG_NOT_FOUND` with "Found <path>/.rr.yaml above it, but didn't use it", usually in a worktree under the main checkout (`.claude/worktrees/...`).

rr doesn't look for `.rr.yaml` above the git top level, because the outer file belongs to another checkout and would make rr run or sync that checkout's code. Copy it in with the `cp` command in `suggestion`, or commit `.rr.yaml` to the branch.

### Task Args Rejected

| Error | Fix |
|-------|-----|
| "rr parses flags before the task sees them" | Put task args after `--`: `rr test -- -k foo` |
| "parallel task '...' doesn't accept extra arguments" (`CONFIG_INVALID`) | Set `forward_args: true` on the task and pass args after `--`, or use `rr run "<cmd> <args>"` |
| "This task is a compound command ..." | Add an `{args}` placeholder to the task's `run` |
| "Can't pass arguments to multi-step tasks" | Use `rr run` for a one-off command |

### Tests Pass but Nothing Ran

Check `details.no_tests` on the result event. A `-k`/`-run`/path filter that matches nothing makes some runners exit 0. If `details.piped_exit_code` is also set, the command pipes into something like `tail`, and the exit code came from the last stage; set `shell: "bash -o pipefail -c"` on the host.

## Diagnostic Commands

| Command | Purpose |
|---------|---------|
| `rr doctor` | Full diagnostic |
| `rr doctor --fix` | Auto-fix fixable issues |
| `rr doctor --requirements` | Check requirement status |
| `rr doctor --path` | Compare login vs interactive shell PATH |
| `rr status` | Host connectivity |
| `rr sync --dry-run` | Preview sync |
| `rr exec "env"` | Check remote environment |

## Debug Checklist

1. **Is SSH working?** `ssh <alias>` should connect without password
2. **Is config valid?** `rr doctor` shows no config errors
3. **Is the host reachable?** `ping <hostname>` or `rr status`
4. **Are tools available?** `rr exec "command -v <tool>"`
5. **Is PATH correct?** `rr exec 'echo $PATH'` (single quotes, so your local shell doesn't expand it)
6. **Is there a lock?** The lock error names the holder; `rr unlock <host>` if it's gone
7. **What did the run print?** Read `details.log_file` from the result event

## Getting Help

```bash
rr --help           # General help
rr <command> --help # Command-specific help
```

Report issues: [GitHub Issues](https://github.com/rileyhilliard/rr/issues)
