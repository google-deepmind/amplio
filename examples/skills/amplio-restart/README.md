# amplio-restart

Lets an agent running inside `amplio serve` restart that same server when you ask,
optionally onto a freshly built binary or with changed environment variables. It
puts the previous binary back if a new one fails to start, and tells the agent how
it went.

Contributed by Jessica Wu ([@innkuika](https://github.com/innkuika)).

See [../README.md](../README.md) for the other skill examples.

## What's inside

```text
SKILL.md                        instructions for agents: when they may restart, and how
scripts/amplio-restart          the tool (Python 3, stdlib only)
scripts/test-amplio-restart.sh  tests against throwaway amplio servers
```

## Why a detached worker

An agent can't restart the server from its bash tool directly: stopping the server
ends the agent's own tool call. So the work is split in two.

**In the agent's tool call** (a second or so, plus the build with `--build`):

1. Read the server's pid from `<data dir>/server.json`, then its argv, environment,
   working directory, umask, binary, parent and controlling terminal from
   `/proc/<pid>`. Record its start time (field 22 of `/proc/<pid>/stat`) so a reused
   pid is never mistaken for it.
2. Refuse what a relaunch can't reproduce: a server in a systemd service's cgroup
   (use `systemctl restart`), and one started with `go run` (its binary is a
   temporary build).
3. Pick how to start it again: in the same tmux pane if its controlling terminal
   is that pane's tty and its parent is the pane's shell, otherwise detached.
4. Take `flock` on `<data dir>/restart.lock`. A second request is refused, and a
   build never swaps the binary under another restart.
5. With `--build`: copy the running binary (from `/proc/<pid>/exe`) to
   `<binary>.prev`, run `make build` with the server's umask, install the result at
   the same path with the old file's mode, and check that `<binary> --version`
   runs. A failed build restores the old file.
6. Start the worker with `setsid` and hand it its instructions on stdin (no state
   file). Print the log path, so that it becomes part of the tool result, and
   return.

**In the worker:**

1. Wait until the tool call's processes are gone (its session, since amplio starts
   every bash call with `setsid`), then until amplio has saved the tool result (a
   `tool_result` event containing the log path). Stopping the server sooner can
   lose that result.
2. Check the pid still has the recorded start time.
3. Stop the server with SIGINT; if it hangs, SIGTERM after 30 s, then SIGKILL.
4. Start it again. The environment is re-read from `/proc/<pid>/environ` just
   before the stop, adjusted by `--unset`/`--set`, and written to a one-shot 0600
   launch spec in the 0700 `<data dir>/restart/`. `amplio-restart __exec <spec>`
   deletes the spec and `execve`s the old argv with exactly that environment,
   umask and directory, so no value ever appears on a command line. In a pane:
   wait for the shell to get its terminal back, leave copy mode, and type that
   short command. Detached: run it with `setsid`, output to a 0600 file (the
   startup banner contains the server token). A marker variable in the new
   environment identifies the new process; children that inherit it are told
   apart by their parent.
   If something else brings the server back first (a `while :; do amplio serve;
   done` loop, a supervisor), the worker doesn't start a second one: it reports
   `restarted WITH PROBLEMS`, says who restarted it, and names the `--build`,
   `--set` or `--unset` that server may not have picked up. That includes a server
   that is slow to come up: if the worker's own start exits while another process
   holds the data dir's lock, the worker waits for that one instead of failing or
   rolling back.
5. Wait until `server.json` names that process and `/api/about` answers (up to
   120 s). If it exits or doesn't answer and the binary was new, stop it, keep it
   as `<binary>.failed`, move `.prev` back, and start again.
6. Health check: startup warnings in the banner and WARN/ERROR lines in the
   server's log that weren't there at the previous restart, fields or models that
   `/api/about` reported before but not after, and with `--test-llms` a probe of
   every configured model.
7. Send the calling session one message with `amplio client api .../notify`:
   `restarted`, `restarted WITH PROBLEMS`, `ROLLED BACK` or `FAILED`. By then
   amplio's boot recovery has resumed that session.

The server token, `?token=` values, passwords inside URLs (`scheme://user:pw@host`
or `scheme://:pw@host`, e.g. a `DATABASE_URL` or `REDIS_URL`) and the values of env
vars whose names look secret (`KEY`, `TOKEN`, `SECRET`, `PASS`, `AUTH`, `CRED`,
`COOKIE`, `DSN`, `PRIVATE`) are never written to the log, the result files, the
`--check` output or the message. No environment is ever stored on disk beyond the
launch spec, which exists for the moment between writing it and the exec; a later
restart removes any spec a killed worker left behind.

## Requirements

Linux (`/proc`; elsewhere it stops with that message), Python 3.9+, and `tmux` if
your server runs in a tmux pane.
`--build` runs `make build` in the source checkout; nothing else is needed.

## Install

1. Make the skill visible to amplio: add `examples/skills` (or a directory you copy
   `amplio-restart/` into) to `[skills] dirs`, as described in
   [configuration](../../../docs/guide/configuration.md#recall-skills-and-lessons).
2. Optionally put the tool on `PATH`:
   ```bash
   ln -s /path/to/amplio/examples/skills/amplio-restart/scripts/amplio-restart ~/bin/amplio-restart
   ```
3. Try it read-only from any shell: `amplio-restart --check`.

To keep a variable you exported in your shell out of the server whenever it is
restarted, set `AMPLIO_RESTART_UNSET="NAME OTHER"` in the server's environment
(the tool reads it from the calling agent's environment, which inherits the
server's).

The environment is copied from the running process, so a variable you changed in
your shell rc file only reaches the server through `--set`, or when you next start
it by hand from a new shell. If something starts amplio for you at boot, update its
environment as well.

## Testing

```bash
make build                                         # the binary under test
examples/skills/amplio-restart/scripts/test-amplio-restart.sh
# with a working model, for the agent-driven tests:
LLM=claude:claude-sonnet-4-6 examples/skills/amplio-restart/scripts/test-amplio-restart.sh
# also the --build tests, given a second, different build:
... test-amplio-restart.sh --new-bin /path/to/other/amplio
```

Each test server gets its own data directory, port and tmux socket (started with
`-f /dev/null` and `/bin/sh`, so your tmux and shell config don't matter) in a
temporary directory; your own server is never touched (the script checks it at the
end).
Covered: an agent restarting the server it runs in, from its own tool call; another
run's tool call in flight during the restart (it is interrupted and redone after
recovery); a refused second restart; a server replaced while the worker waits;
the pid-reuse guard; rollback from a broken binary, detached and in a pane; a
failed build; `--build` onto a new binary, keeping the binary's mode and running
`make` with the server's umask; `--set`/`--unset` and the env diff; `--test-llms`
flagging a model that doesn't answer; redaction (including URL passwords), and no
environment left on disk or on a command line; refusing systemd services and
`go run`; a server under a restart loop, and one from a supervisor that takes the
data dir first but is slow to come up; a non-ASCII data dir; and the Linux check.

## Notes on amplio behaviour

- **SIGINT.** `amplio serve` shuts down cleanly on SIGINT (Ctrl-C), so that is what
  amplio-restart sends. It only escalates to SIGTERM and SIGKILL if the server
  hasn't exited after 30 s, and reports that as a problem.
- **Switching model backends.** Anthropic models sign their thinking blocks per
  backend. If `--set` moves the server to a different project (or another
  backend), sessions resumed after the restart replay blocks that the new backend
  may reject (400 "Invalid `signature` in `thinking` block"). Unless your amplio
  version retries without the stale blocks, expect existing sessions on Claude
  models to fail after such a switch; new runs are fine.

## Limits

- Not for servers under systemd or another supervisor that restarts them: use the
  supervisor. A shell loop around `amplio serve` works, but the loop does the
  relaunch, so `--build`/`--set`/`--unset` only apply if the loop picks them up.

- Not zero-downtime: the server is down for a few seconds, and every in-flight
  tool call is interrupted.
- Pane relaunch types into your terminal. Don't type in that pane during the few
  seconds of the restart.
- Variables set only for the original command in a pane (`FOO=1 amplio serve`) are
  kept, because the launcher sets the exact old environment.
- If both the new binary and the previous one fail to start, the server stays down
  and the result says so; there is nothing left to roll back to.
