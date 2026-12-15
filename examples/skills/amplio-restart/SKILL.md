---
name: amplio-restart
description: |
  Restart the amplio server this agent runs inside, optionally onto a freshly
  built binary (with automatic rollback if it fails to start) or with changed
  environment variables (e.g. a different model backend project). Use ONLY when
  the operator explicitly asks to restart amplio, pick up a new amplio build, or
  relaunch the server with different settings. Never on your own initiative.
license: Apache-2.0
---

# amplio-restart: restart the server you run in

The tool is `scripts/amplio-restart` in this skill's directory. The operator may
have put it on `PATH` as `amplio-restart`; if not, run it by its full path. It
works on Linux only: it reads the running server from `/proc`.

You cannot stop the server yourself: that would end your own tool call. So
`amplio-restart` only runs checks, starts a detached worker, and returns. Once
your tool call has ended and amplio has saved its result, the worker stops the
server with SIGINT (a clean shutdown) and starts it again with the same command,
environment, working directory and umask. If the server was started from a tmux
pane's shell, the worker types the command into that pane; otherwise it starts the
server detached. Then it checks the new server and sends you **one** message.
The server is down for a few seconds. On boot amplio resumes every interrupted
session, yours included.

## When you may use it

- **Only when the operator asks.** A restart interrupts every run's in-flight
  tool calls. Each gets a "tool execution interrupted" result, and its agent has to
  decide whether to redo the call. Background processes started by earlier calls
  keep running.
- **Check how busy the server is first:** `amplio client list | head -20`. If other
  runs are in the middle of heavy work (long builds, evaluations, big tool calls),
  tell the operator which ones and ask before restarting.
- Don't fetch new source yourself unless the operator asked for that. If they want
  new upstream code, they update the checkout, then either run `make build`
  themselves and ask for a plain restart, or ask you to use `--build`.

## The flow: ask, check, restart, await

A server run by systemd or started with `go run` is refused at once (exit 1, with
what to do instead, such as `systemctl --user restart <unit>`); tell the operator
and stop there.

1. **Dry run** (changes nothing): `amplio-restart --check [same flags]`. It shows the
   pid, the binary (and whether the file on disk is a new build), the relaunch
   mode (pane or detached), how the environment will change (`-` dropped, `+`
   added, `~` changed, with secret-looking values hidden), and who will be
   notified. Show it to the operator if anything looks surprising.
2. **Restart.** Make this the **last command of its bash call**, with nothing left
   running in the background, and call `await_event` (timeout 300 or more)
   **in the same turn**:
   ```bash
   amplio-restart --reason "operator asked: <why>"
   # build the server's source checkout first; give this bash call a timeout of
   # at least 900 s, the build's own limit (--build-timeout):
   amplio-restart --build --reason "..."
   # change environment variables in the relaunched server:
   amplio-restart --set NAME=VALUE --unset OTHER --test-llms --reason "..."
   ```
   The bash result lists the detached worker as still running in its BACKGROUND
   note. Leave it alone: it is the restart, and killing it can leave the server
   down.
3. **Read the result.** After the restart you are resumed, then you get one message
   starting with `amplio-restart:`:
   - `restarted`: done. Pass on pid old→new, downtime, sessions resumed, version.
   - `restarted WITH PROBLEMS`: the server is up, but something is new since the
     last start: startup warnings (✗/! banner lines), WARN/ERROR log lines, a field
     or model missing from `/api/about`, a model failing `--test-llms`, or a shutdown
     that needed SIGTERM. Report the list. An expected change (you removed models
     from the config) can show up here too.
   - `ROLLED BACK`: the new binary did not start. The previous binary is back in
     place and running, the failed one is kept as `<binary>.failed`, and its last
     output is in the message.
   - `FAILED`: nothing was done (another restart is in progress, or the server
     changed while the worker waited), or the server is down. If it is down you
     won't be resumed; the operator finds the message in the log and in the tmux
     pane.
4. **Tell the operator** in plain words. After `ROLLED BACK`, `WITH PROBLEMS` or
   `FAILED`, **don't retry on your own**: a second attempt usually fails the same
   way. Wait for the operator.

If no message arrives, `amplio-restart --status` prints the last result. The
worker's log is `<data dir>/logs/restart-<time>.log`.

## Flags

| flag | effect |
| --- | --- |
| `--check` | checks and plan only; changes nothing |
| `--status` | print the last restart's result |
| `--build` | `make build` in the binary's source checkout (or `--src DIR`), swap the binary, keep the running one for rollback; a failed build changes nothing (exit 3) |
| `--set NAME=VALUE` | set or override an env var in the relaunched server (repeatable; applied after copying the old env and `--unset`) |
| `--unset NAME` | drop an env var (repeatable); `$AMPLIO_RESTART_UNSET` adds a default list |
| `--test-llms` | after the restart, probe every configured model through `/api/about/test-llm`; use it when the backend project, credentials or model list changed |
| `--detached` | relaunch detached even if the server ran in a tmux pane |
| `--also RUN/SESSION` | also send the result to another session (repeatable) |
| `--data-dir DIR` | the server to restart (default `$AMPLIO_DATA_DIR`, else `~/.amplio`) |

Exit codes of the foreground call: 0 scheduled, 1 check failed, 2 another restart
is in progress, 3 the build failed.
