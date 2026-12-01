# tlock

A memory-budgeted FIFO queue for test runs, so parallel coding agents (or people) can't OOM the
machine by starting several test suites, type checks or e2e runs at once.

```console
$ tlock run -- pnpm test
tlock: queued #42 class=full position=2 waiting for: #41 "pnpm test:e2e" in ~/code/app (e2e, running 1m12s)
tlock: acquired #42 after 1m40s (class=full limit=12.0G)
...
tlock: done #42 exit=0 in 2m3s peak=5.1G
```

## Requirements

- Linux or macOS. Windows isn't supported.
- Linux: systemd with a user session and cgroup v2 for the per-run memory cap. Without
  `systemd-run --user`, runs are still queued, just not capped.
- Go 1.27+ to build.

## Install

```sh
go install github.com/bradlycarpenter/tlock/cmd/tlock@latest
```

Or from a checkout: `go build -o ~/.local/bin/tlock ./cmd/tlock`.

## Usage

```
tlock run [--class C] [--no-wait] [--max-wait D] [--agent NAME] -- CMD...
tlock status [--json]   who is running and who is waiting
tlock watch             live status
tlock hook [--deny]     Claude Code PreToolUse hook
tlock config            print the config path and the built-in defaults
tlock version
```

- Each run reserves its class's memory. A run starts once everything ahead of it, running or
  waiting, plus its own reservation fits in `budget`. Strict FIFO: small runs never overtake a
  waiting big one. A class larger than the budget runs alone.
- Without `--class`, the class comes from the first matching `[[rule]]`, looking one level into
  shell scripts the command runs; otherwise `default_class`.
- Each run is capped at its class's memory (`cgroup = false` turns this off). Exceeding it kills
  only that run; tlock reports `OOM-KILLED` and exits 137.
  - Linux: the run executes in a systemd user scope with `MemoryMax` = class memory,
    `MemorySwapMax=0`, `OOMPolicy=kill`. The kernel enforces it.
  - macOS has no enforced per-process limit, so a watchdog sums the resident memory of the run's
    process tree every 250ms and SIGKILLs the tree once it's over. It's a soft cap: a fast
    allocation can overshoot between checks, and processes that daemonize away from the tree
    aren't counted. Compressed memory isn't counted either, so set classes a bit lower than on
    Linux.
- No daemon. Tickets are flock'ed files in `$XDG_RUNTIME_DIR/tlock`, or in the user cache
  directory (`~/Library/Caches/tlock/queue` on macOS) when that's unset. Override with `TLOCK_DIR`.
  The kernel drops the lock when the owner dies, so there are no stale locks. On Linux, killing
  tlock kills its command; on macOS a command whose tlock was SIGKILLed keeps running and keeps
  its slot until it exits.
- Nested `tlock run` (e.g. a test script that calls tlock) runs straight through.
- Output: `tlock:` lines on stderr (`queued`, `acquired`, `done exit=N peak=…`). The exit code is
  the command's; 3 means tlock itself gave up (`--no-wait`, `--max-wait`).

## Configuration

`~/.config/tlock/config.toml` (or `$XDG_CONFIG_HOME/tlock/config.toml`). Run `tlock config` to see
the built-in defaults, which are:

| class   | memory | matched by (summary)                                         |
|---------|--------|--------------------------------------------------------------|
| `e2e`   | 12G    | playwright, cypress, `* e2e` scripts                         |
| `types` | 4G     | tsc, vue-tsc, tsgo, `check-types` / `typecheck` scripts      |
| `unit`  | 4G     | jest/vitest/mocha or `test` scripts aimed at one file or `-t` |
| `full`  | 12G    | jest/vitest/mocha, `test` scripts, `go test`, `cargo test`, pytest |

with `budget = "12G"`. Set only what you want to change; keys you set replace the defaults, and
setting any `[[rule]]` replaces the whole rule list:

```toml
budget = "24G"

[class.e2e]
memory = "8G"
```

Size the budget below what you can afford to lose to tests, leaving room for your desktop,
editors and the agents themselves.

## Claude Code hook

Add to `~/.claude/settings.json`:

```json
"hooks": {
  "PreToolUse": [
    { "matcher": "Bash", "hooks": [{ "type": "command", "command": "tlock hook", "timeout": 5 }] }
  ]
}
```

Use the full path to `tlock` if it isn't on the `PATH` Claude Code sees.

The hook rewrites Bash commands that match a rule to `tlock run -- …`, moves them to the background
when the queue is busy (Claude is notified on exit), and raises the foreground timeout to 10
minutes. Leading `cd dir &&` steps stay outside the wrapper so the directory change sticks; the
rest runs in a fresh `bash -c` (or `zsh -c` when `$SHELL` is zsh), so shell functions and aliases
aren't available inside it. A config error never blocks commands: the hook lets them through
unwrapped and prints the error. It makes no permission decision, so the normal permission flow applies to the rewritten
command. If your Claude Code version ignores the rewrite, use `tlock hook --deny`, which blocks the
call and tells Claude the exact `tlock run` command to use.

Other agents can call `tlock run` directly; give each one an `--agent` label to tell them apart
in `tlock status`.

## License

[MIT](LICENSE)
