#!/usr/bin/env bash
# Copyright 2026 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Tests for amplio-restart against THROWAWAY amplio servers (never your real one).
#
#   test-amplio-restart.sh [--keep] [--no-agent] [--new-bin PATH] [--src DIR]
#
# Each test server gets its own data dir, port and tmux socket under $WORK
# (default: a fresh directory under ${TMPDIR:-/tmp}; removed unless --keep).
#
#   GOOD_BIN   amplio binary to test with (default: <repo>/amplio, else `amplio` on PATH);
#              copied, never modified
#   LLM        a working model spec (e.g. LLM=claude:claude-sonnet-4-6 with
#              ANTHROPIC_API_KEY set). Without it the agent-driven tests (T2, T2b, T14)
#              are skipped; everything else needs no model at all.
#   --new-bin  a second, different amplio build: enables the --build tests (T8, T9)
#   --src DIR  or an amplio checkout to really `make build` for T8
#
# Needs Linux (/proc), python3, tmux, curl, flock.
set -u
HERE=$(cd "$(dirname "$0")" && pwd)
RESTART=${RESTART:-$HERE/amplio-restart}
REPO=$(cd "$HERE/../../../.." 2>/dev/null && pwd)
if [ -z "${GOOD_BIN:-}" ]; then
  if [ -x "$REPO/amplio" ]; then GOOD_BIN=$REPO/amplio; else GOOD_BIN=$(command -v amplio || true); fi
fi
[ -x "${GOOD_BIN:-}" ] || { echo "no amplio binary: build one (make build) or set GOOD_BIN"; exit 2; }
for t in python3 tmux curl flock; do command -v $t >/dev/null || { echo "needs $t"; exit 2; }; done
NEW_BIN="" SRC="" KEEP=0 AGENT=1
while [ $# -gt 0 ]; do case $1 in
  --keep) KEEP=1;; --no-agent) AGENT=0;; --new-bin) NEW_BIN=$2; shift;; --src) SRC=$2; shift;;
  *) echo "unknown arg $1"; exit 2;; esac; shift; done
WORK=${WORK:-$(mktemp -d "${TMPDIR:-/tmp}/amplio-restart-test.XXXXXX")}
mkdir -p "$WORK"/{bin,data/logs}
D=$WORK/data B=$WORK/bin SOCK=$WORK/tmux.sock
PORT=$(python3 -c 'import socket;s=socket.socket();s.bind(("127.0.0.1",0));print(s.getsockname()[1])')
LLM=${LLM:-}
[ -z "$LLM" ] && AGENT=0
# A model that never answers: enough for `serve` to start, and the failing entry for --test-llms.
DEAD_LLM='openai{base_url=http://127.0.0.1:9/v1}:no-such-model'
REAL_DIR=${AMPLIO_DATA_DIR:-$HOME/.amplio}
REAL_PID=$(python3 -c "import json;print(json.load(open('$REAL_DIR/server.json'))['pid'])" 2>/dev/null || echo none)
REAL_ST=$(awk '{print $22}' /proc/$REAL_PID/stat 2>/dev/null)
PASS=0 FAIL=0 RESULTS=()
ok()   { PASS=$((PASS+1)); RESULTS+=("PASS  $*"); echo "PASS  $*"; }
bad()  { FAIL=$((FAIL+1)); RESULTS+=("FAIL  $*"); echo "FAIL  $*"; }
check(){ local name=$1; shift; if "$@"; then ok "$name"; else bad "$name"; fi; }
log()  { echo "--- $*"; }
am()   { "$B/amplio" --data-dir "$D" "$@"; }
sj()   { python3 -c "import json,sys;print(json.load(open('$D/server.json')).get('$1',''))" 2>/dev/null; }
res()  { python3 -c "import json,sys;d=json.load(open('$D/restart/last-result.json'));v=d.get('$1','');print(json.dumps(v) if isinstance(v,(list,dict)) else v)" 2>/dev/null; }
alive(){ [ -n "$1" ] && kill -0 "$1" 2>/dev/null; }
up()   { am client api /api/about >/dev/null 2>&1; }
wait_up(){ for _ in $(seq 120); do up && return 0; sleep 0.5; done; return 1; }
# wait for a new last-result.json (newer than marker file $1), up to $2 s
wait_result(){ for _ in $(seq $(( $2 * 2 ))); do [ "$D/restart/last-result.json" -nt "$1" ] && return 0; sleep 0.5; done; return 1; }
real_untouched(){ [ "$REAL_PID" = none ] || [ "$(awk '{print $22}' /proc/$REAL_PID/stat 2>/dev/null)" = "$REAL_ST" ]; }

cleanup(){
  local p; p=$(sj pid); [ -n "$p" ] && alive "$p" && kill -INT "$p" && sleep 2
  for p in $(pgrep -f "$B/amplio" ; pgrep -f -- "--listen 127.0.0.1:$PORT"; pgrep -f "$WORK/standby.py"); do kill -INT "$p" 2>/dev/null; done
  [ -n "${UNIT:-}" ] && { systemctl --user stop "$UNIT"; systemctl --user reset-failed "$UNIT"; } 2>/dev/null
  tmux -S "$SOCK" kill-server 2>/dev/null
  if [ $KEEP = 0 ]; then rm -rf "$WORK"; else echo "kept $WORK"; fi
}
trap cleanup EXIT

# ---------------------------------------------------------------- setup
cp "$GOOD_BIN" "$B/amplio"; chmod 750 "$B/amplio"
write_config(){   # $1 = run llms, as the body of a TOML list; $2 = system model (default: $LLM)
  local sys=${2:-${LLM:-$DEAD_LLM}}
  cat > "$D/config.toml" <<EOF
system_llm_hq   = '$sys'
system_llm_fast = '$sys'
[run]
llms = [$1]
[skills]
dirs = []
EOF
}
if [ -n "$LLM" ]; then write_config "'$LLM'"; else write_config "'$DEAD_LLM'"; fi
log "work dir $WORK, port $PORT, real server pid $REAL_PID (must stay untouched)"
# A shell in its own tmux server stands in for the operator's pane. EXAMPLE_API_KEY
# is in AMPLIO_RESTART_UNSET (the default drop list) and must not reach the new
# server; EXAMPLE_KEEP must.
export AMPLIO_RESTART_UNSET=EXAMPLE_API_KEY
env -u TMUX -u TMUX_PANE -u AMPLIO_RUN_ID -u AMPLIO_SESSION_ID -u AMPLIO_ARTIFACT_DIR -u AMPLIO_NOTIFY -u AMPLIO_DATA_DIR \
  EXAMPLE_API_KEY=fake-example-key-SHOULD-BE-STRIPPED EXAMPLE_KEEP=kept-value \
  SHELL=/bin/sh tmux -f /dev/null -S "$SOCK" new-session -d -s t -x 220 -y 50 /bin/sh
sleep 0.5
tmux -S "$SOCK" send-keys -t t "umask 0027; cd $B && AMPLIO_DATA_DIR=$D AMPLIO_TEST_SECRET_TOKEN=s3cr3t-value-xyz ./amplio serve --listen 127.0.0.1:$PORT" Enter
wait_up || { echo "test server did not start"; tmux -S "$SOCK" capture-pane -p -t t | tail; exit 1; }
TOKEN=$(sj token)
log "test server pid $(sj pid) up in tmux pane"

# ---------------------------------------------------------------- T1 --check
out=$("$RESTART" --data-dir "$D" --check 2>&1); echo "$out" | sed 's/^/    /'
check "T1 --check: sees pane mode" grep -q "relaunch: pane" <<<"$out"
check "T1 --check: drops EXAMPLE_API_KEY (AMPLIO_RESTART_UNSET)" grep -q -- "- EXAMPLE_API_KEY" <<<"$out"
check "T1 --check: no secret values printed" bash -c "! grep -qE 's3cr3t|fake-example|$TOKEN' <<<\"\$0\"" "$out"

# ---------------------------------------------------------------- T2 agent-driven restart, tool call in flight
if [ $AGENT = 1 ]; then
  log "T2b setup: another run with a long tool call that will be in flight during the restart"
  RUNB=$(am client submit --llm "$LLM" --title restart-inflight --task "Make exactly ONE bash tool call with command: sleep 40; echo SLEPT-OK
If that call fails or is interrupted for any reason, run it once more. Then reply with the word DONE and stop." 2>&1 | grep -oE '[a-z0-9]{8}' | head -1)
  for _ in $(seq 90); do am client api "/api/runs/$RUNB/sessions/main-agent/events" 2>/dev/null | grep -q 'sleep 40' && break; sleep 1; done
  sleep 3; log "run $RUNB has its sleep in flight"
  log "T2: an agent in the test server restarts it from its own bash tool call"
  touch "$WORK/m2"; OLD=$(sj pid)
  TASK="This is a test of a restart tool. Do exactly this, nothing else:
1. Make ONE bash tool call whose command is exactly:  $RESTART --data-dir $D --reason t2-test
2. In the same turn, call await_event with timeout 300.
3. When a message starting with 'amplio-restart:' arrives, reply with its first line verbatim and stop."
  RUN=$(am client submit --llm "$LLM" --title restart-t2 --task "$TASK" 2>&1 | grep -oE '[a-z0-9]{8}' | head -1)
  log "run $RUN"
  if wait_result "$WORK/m2" 300; then
    cat "$D/restart/last-result.json" | sed 's/^/    /'
    NEW=$(sj pid)
    check "T2 status restarted" grep -q '^restarted' <<<"$(res status)"
    check "T2 new pid differs and is alive" bash -c "[ '$NEW' != '$OLD' ] && kill -0 $NEW"
    check "T2 relaunched in the tmux pane (parent = pane shell)" bash -c "[ \$(ps -o ppid= $NEW) = \$(tmux -S $SOCK display -p -t t '#{pane_pid}') ]"
    check "T2 waited for the saved tool_result" grep -q 'amplio saved the tool result' "$(res log)"
    check "T2 clean SIGINT shutdown" grep -q 'clean shutdown: yes' "$(res log)"
    check "T2 EXAMPLE_API_KEY stripped, other env kept" bash -c "e=\$(tr '\0' '\n' </proc/$NEW/environ); ! grep -q ^EXAMPLE_API_KEY= <<<\"\$e\" && grep -qx 'EXAMPLE_KEEP=kept-value' <<<\"\$e\" && grep -q '^AMPLIO_TEST_SECRET_TOKEN=s3cr3t' <<<\"\$e\" && grep -q \"^AMPLIO_DATA_DIR=$D\" <<<\"\$e\""
    check "T2 same argv/cwd/umask" bash -c "[ \"\$(tr '\0' ' ' </proc/$NEW/cmdline)\" = './amplio serve --listen 127.0.0.1:$PORT ' ] && [ \$(readlink /proc/$NEW/cwd) = $B ] && grep -q 'Umask:.*0027' /proc/$NEW/status"
    check "T2 >=1 session resumed by recovery" bash -c "[ \"\$(python3 -c \"import json;print(json.load(open('$D/restart/last-result.json'))['resumed'] or 0)\")\" -ge 1 ]"
    # the agent must get the notification and act on it after the restart
    got=0; for _ in $(seq 120); do
      ev=$(am client api "/api/runs/$RUN/sessions/main-agent/events" 2>/dev/null)
      if python3 - "$ev" <<'EOF'
import json,sys
ev=json.loads(sys.argv[1]); seen=False
for e in ev:
    x=e["event"]; c=json.dumps(x.get("content",""))
    if x.get("type") in ("user","message","system","environment") and "amplio-restart: restarted" in c and x.get("type")!="tool_result": seen=True
    elif seen and x.get("type")=="assistant" and "amplio-restart" in json.dumps(x): sys.exit(0)   # text or a conclude/tool call
sys.exit(1)
EOF
      then got=1; break; fi; sleep 2; done
    check "T2 session resumed, got the notification and replied with it" [ $got = 1 ]
    # T2b: the run whose tool call was cut by the restart must be resumed and finish
    gotb=0; for _ in $(seq 90); do
      am client api "/api/runs/$RUNB/sessions/main-agent/events" > "$WORK/b.json" 2>/dev/null
      python3 - "$WORK/b.json" <<'EOF2' && { gotb=1; break; }
import json,sys
ev=json.load(open(sys.argv[1]))
res=[json.dumps(e["event"].get("content",""))[:200] for e in ev if e["event"].get("type")=="tool_result"]
done=any(e["event"].get("type")=="assistant" and "DONE" in json.dumps(e["event"]) for e in ev) and any("SLEPT-OK" in r for r in res)
if done: print("    in-flight run tool results:", *res, sep="\n      "); sys.exit(0)
sys.exit(1)
EOF2
      sleep 2; done
    check "T2b run with a tool call in flight was resumed after the restart and finished" [ $gotb = 1 ]
  else
    bad "T2 no restart result within 300s"; tail -20 "$D"/logs/restart-*.log 2>/dev/null
  fi
fi

# ---------------------------------------------------------------- T3 concurrent restart refused
log "T3: second restart while one is in progress"
touch "$WORK/pause" "$WORK/m3"; OLD=$(sj pid); OLD_ST=$(awk '{print $22}' /proc/$OLD/stat)
AMPLIO_RESTART_TEST_PAUSE="$WORK/pause" "$RESTART" --data-dir "$D" --no-session >/dev/null 2>&1
out=$("$RESTART" --data-dir "$D" --no-session 2>&1); rc=$?
echo "    rc=$rc: $out"
check "T3 second restart refused (exit 2)" bash -c "[ $rc = 2 ] && grep -q 'already in progress' <<<\"$out\""

# ---------------------------------------------------------------- T4 server changed under the worker
log "T4: server replaced while the worker waits -> worker must not touch the new one"
kill -INT "$OLD"; for _ in $(seq 50); do alive "$OLD" || break; sleep 0.2; done
( umask 0022; cd "$B" && AMPLIO_DATA_DIR=$D setsid ./amplio serve --listen 127.0.0.1:$PORT >"$WORK/manual.out" 2>&1 & )
wait_up; MAN=$(sj pid)
rm -f "$WORK/pause"; wait_result "$WORK/m3" 60
echo "    $(res status): $(res detail)"
check "T4 worker refused (FAILED, did nothing)" bash -c "[ '$(res status)' = FAILED ] && grep -q 'no longer the process' <<<\"$(res detail)\""
check "T4 the replacement server is untouched" bash -c "kill -0 $MAN && [ \$(python3 -c \"import json;print(json.load(open('$D/server.json'))['pid'])\") = $MAN ]"

# ---------------------------------------------------------------- T5 pid reuse (start-time mismatch)
log "T5: live pid with a different start time (pid reuse) is never signalled"
# A real restart request for the live server (real binary, exe inode, argv...), except
# that the recorded start time is not this process's: as if the pid had been reused.
PYTHONDONTWRITEBYTECODE=1 python3 - "$D" "$RESTART" <<'EOF'
import importlib.machinery, importlib.util, json, os, subprocess, sys
d, restart = sys.argv[1], sys.argv[2]
loader = importlib.machinery.SourceFileLoader("ar", restart)
spec = importlib.util.spec_from_loader("ar", loader); ar = importlib.util.module_from_spec(spec); loader.exec_module(ar)
srv = ar.describe_server(d)
srv.pop("env")
srv["starttime"] = str(int(srv["starttime"]) + 12345)
state = dict(rid="t5", data_dir=d, log=f"{d}/logs/restart-t5.log", srv=srv, unset=[], sets={}, caller=None,
             call_sid=-1, build=None, new_binary=False, reason="t5", also=[], test_llms=False, test_pause=None)
with open(state["log"], "w") as log:
    subprocess.run([sys.executable, restart, "__worker"], input=json.dumps(state).encode(),
                   stdout=log, stderr=subprocess.STDOUT)
EOF
echo "    $(res status): $(res detail)"
check "T5 refused on start-time mismatch" bash -c "[ '$(res rid)' = t5 ] && [ '$(res status)' = FAILED ] && grep -q 'pid reused' $D/restart/last-result.json"
check "T5 server with the reused pid still alive, still the one in server.json" bash -c "kill -0 $MAN && [ \$(python3 -c \"import json;print(json.load(open('$D/server.json'))['pid'])\") = $MAN ]"

# ---------------------------------------------------------------- T6 rollback on a broken new binary
log "T6: binary on disk replaced by a broken one -> ROLLED BACK"
GOOD_INODE=$(stat -c %i /proc/$MAN/exe)
mv "$B/amplio" "$B/amplio.good"; cp "$B/amplio.good" "$B/amplio.keep"
cat > "$B/amplio" <<'EOF'
#!/bin/sh
[ "$1" = --version ] && { echo "amplio dev · broken"; exit 0; }
echo "panic: this build is broken on purpose" >&2; exit 1
EOF
chmod 750 "$B/amplio"; rm -f "$B/amplio.good"
touch "$WORK/m6"
"$RESTART" --data-dir "$D" --no-session | sed 's/^/    /'
wait_result "$WORK/m6" 200
echo "    $(res status): $(res detail | head -3)"
check "T6 status ROLLED BACK" [ "$(res status)" = "ROLLED BACK" ]
check "T6 good binary back in place, broken kept as .failed" bash -c "cmp -s $B/amplio $B/amplio.keep && grep -q broken $B/amplio.failed"
check "T6 server up again on the good binary" bash -c "curl -sf http://127.0.0.1:$PORT/api/about >/dev/null"
check "T6 failure output reported" grep -q 'broken on purpose' "$D/restart/last-result.json"
rm -f "$B/amplio.failed" "$B/amplio.keep"

# ---------------------------------------------------------------- T7 --build failure leaves everything as it was
log "T7: --build with a failing build"
mkdir -p "$WORK/badsrc/cmd/amplio"; printf 'build:\n\t@echo compiling...; exit 7\n' > "$WORK/badsrc/Makefile"
BEFORE=$(sha1sum < "$B/amplio"); P7=$(sj pid)
out=$("$RESTART" --data-dir "$D" --no-session --build --src "$WORK/badsrc" 2>&1); rc=$?
echo "$out" | tail -3 | sed 's/^/    /'
check "T7 exit 3, binary unchanged, server untouched" bash -c "[ $rc = 3 ] && [ \"\$(sha1sum < $B/amplio)\" = '$BEFORE' ] && [ \$(python3 -c \"import json;print(json.load(open('$D/server.json'))['pid'])\") = $P7 ]"
check "T7 lock released after the failed build" bash -c "flock -n $D/restart.lock true"

# ---------------------------------------------------------------- T8 --build onto a new binary, detached
if [ -n "$SRC" ] || [ -n "$NEW_BIN" ]; then
  log "T8: --build (src ${SRC:-<fake make that installs $NEW_BIN>}) + --detached"
  if [ -z "$SRC" ]; then
    SRC=$WORK/fakesrc; mkdir -p "$SRC/cmd/amplio"
    printf 'build:\n\tcp %s amplio\n' "$NEW_BIN" > "$SRC/Makefile"
  fi
  touch "$WORK/m8"; OLDV=$(am client api /api/about | python3 -c 'import json,sys;print(json.load(sys.stdin)["commit"][:7])')
  "$RESTART" --data-dir "$D" --no-session --build --src "$SRC" --detached | sed 's/^/    /'
  wait_result "$WORK/m8" 200
  echo "    $(res status): $(res detail)"
  NEWV=$(am client api /api/about | python3 -c 'import json,sys;print(json.load(sys.stdin)["commit"][:7])')
  check "T8 restarted onto the new build ($OLDV -> $NEWV)" bash -c "grep -q '^restarted' <<<'$(res status)' && cmp -s /proc/$(sj pid)/exe $B/amplio && ! cmp -s $B/amplio $B/amplio.prev"
  check "T8 relaunched detached (own session, no tty)" bash -c "[ '$(res mode)' = detached ] && [ \$(ps -o tty= $(sj pid)) = '?' ]"
  check "T8 .prev holds the old binary" test -s "$B/amplio.prev"
  # T9: a detached server (no tmux parent) is relaunched detached automatically
  touch "$WORK/m9"; "$RESTART" --data-dir "$D" --no-session >/dev/null; wait_result "$WORK/m9" 120
  check "T9 restart of a detached server -> detached ($(res status))" bash -c "grep -q '^restarted' <<<'$(res status)' && [ '$(res mode)' = detached ]"
  check "T9 detached output file is private (0600)" bash -c "[ \$(stat -c %a \$(ls -t $D/logs/serve-*.out | head -1)) = 600 ]"
fi

# ---------------------------------------------------------------- T21 in-place --build: binary mode and umask
log "T21: in-place --build that writes the binary 0700 keeps the old mode; make runs with the server's umask"
U21=$(awk '/^Umask:/{print $2}' "/proc/$(sj pid)/status"); WANT21=$(printf '%o' $(( 0666 & ~0$U21 )))
chmod 751 "$B/amplio"; mkdir -p "$B/cmd/amplio"
printf 'build:\n\tcp amplio amplio.new && chmod 700 amplio.new && mv amplio.new amplio\n\techo built > side.txt\n' > "$B/Makefile"
touch "$WORK/m21"; "$RESTART" --data-dir "$D" --no-session --build >/dev/null; rc21=$?; wait_result "$WORK/m21" 120; w21=$?
check "T21 binary mode kept (751) after an in-place build ($(res status))" bash -c "[ $rc21 = 0 ] && [ $w21 = 0 ] && [ \$(stat -c %a $B/amplio) = 751 ] && grep -q '^restarted' <<<'$(res status)'"
check "T21 make ran with the server's umask $U21 (side file $WANT21, not the worker's 600)" bash -c "[ '$U21' != 0077 ] && [ \$(stat -c %a $B/side.txt) = $WANT21 ]"
rm -rf "$B/Makefile" "$B/cmd" "$B/side.txt"

# ---------------------------------------------------------------- T10 redaction
log "T10: no secrets in logs/results"
TOKEN=$(sj token)
check "T10 no token / secret env values in restart logs and results" bash -c "! grep -rqE 's3cr3t-value|fake-example-key|$TOKEN' $D/logs/restart-*.log $D/restart/"

# ---------------------------------------------------------------- T12 rollback when the server runs in a tmux pane
log "T12: broken new binary, server in a tmux pane -> ROLLED BACK, good one back in the pane"
P=$(sj pid); kill -INT "$P"; for _ in $(seq 50); do alive "$P" || break; sleep 0.2; done
[ -f "$B/amplio.prev" ] && cp "$B/amplio" "$B/amplio.cur"
tmux -S "$SOCK" send-keys -t t "cd $B && AMPLIO_DATA_DIR=$D AMPLIO_TEST_SECRET_TOKEN=s3cr3t-value-xyz ./amplio serve --listen 127.0.0.1:$PORT" Enter
wait_up; P=$(sj pid); cp "$B/amplio" "$B/amplio.keep"
mv "$B/amplio" "$B/amplio.old"; printf '#!/bin/sh\n[ "$1" = --version ] && { echo "amplio dev"; exit 0; }\necho "panic: broken in pane" >&2; exit 1\n' > "$B/amplio"; chmod 750 "$B/amplio"; rm -f "$B/amplio.old"
touch "$WORK/m12"; "$RESTART" --data-dir "$D" --no-session >/dev/null; wait_result "$WORK/m12" 120
echo "    $(res status): $(res detail | head -1)"
check "T12 ROLLED BACK in pane mode" bash -c "[ '$(res status)' = 'ROLLED BACK' ] && [ '$(res mode)' = pane ]"
check "T12 good binary restored, server up, parent = pane shell" bash -c "cmp -s $B/amplio $B/amplio.keep && [ \$(ps -o ppid= $(sj pid)) = \$(tmux -S $SOCK display -p -t t '#{pane_pid}') ]"
check "T12 failure output captured from the pane" grep -q 'broken in pane' "$D/restart/last-result.json"

# ---------------------------------------------------------------- T13 --set / --unset env changes
log "T13: --set NAME=VALUE overrides/adds env in the relaunched server; secrets never printed"
out=$("$RESTART" --data-dir "$D" --check --set EXAMPLE_KEEP=t13-changed --set EXAMPLE_REGION=t13-loc \
      --set T13_NEW=hello --set T13_API_KEY=t13-secret-value-qq --unset AMPLIO_TEST_SECRET_TOKEN 2>&1)
echo "$out" | sed -n '/changes vs/,/env (non-secret/p' | sed 's/^/  /'
check "T13 --check shows the diff with non-secret values" bash -c "grep -q '~ EXAMPLE_KEEP: kept-value -> t13-changed' <<<\"\$0\" && grep -q '+ T13_NEW=hello' <<<\"\$0\" && grep -q -- '- AMPLIO_TEST_SECRET_TOKEN' <<<\"\$0\"" "$out"
check "T13 --check never prints secret-named values" bash -c "grep -q '+ T13_API_KEY=<redacted>' <<<\"\$0\" && ! grep -qE 't13-secret-value|s3cr3t' <<<\"\$0\"" "$out"
o1=$("$RESTART" --data-dir "$D" --check --set 1BAD=x 2>&1); r1=$?; o2=$("$RESTART" --data-dir "$D" --check --set NOEQUALS 2>&1); r2=$?
check "T13 invalid --set rejected (bad name, missing =)" bash -c "[ $r1 != 0 ] && [ $r2 != 0 ] && grep -q 'NAME=VALUE' <<<'$o1$o2'"
touch "$WORK/m13"
# Config is read at startup: add a model that can't answer, so --test-llms has something to flag.
if [ -n "$LLM" ]; then write_config "'$LLM', '$DEAD_LLM'"; fi
"$RESTART" --data-dir "$D" --no-session --test-llms --set EXAMPLE_KEEP=t13-changed --set EXAMPLE_REGION=t13-loc \
   --set T13_NEW=hello --set T13_API_KEY=t13-secret-value-qq --unset AMPLIO_TEST_SECRET_TOKEN >/dev/null
wait_result "$WORK/m13" 120; P13=$(sj pid); echo "    $(res status): $(res detail)"
check "T13 relaunched server has the new env" bash -c "e=\$(tr '\0' '\n' </proc/$P13/environ); grep -qx EXAMPLE_KEEP=t13-changed <<<\"\$e\" && grep -qx EXAMPLE_REGION=t13-loc <<<\"\$e\" && grep -qx T13_NEW=hello <<<\"\$e\" && grep -qx T13_API_KEY=t13-secret-value-qq <<<\"\$e\" && ! grep -q AMPLIO_TEST_SECRET_TOKEN <<<\"\$e\" && ! grep -q ^EXAMPLE_API_KEY= <<<\"\$e\""
check "T13 --test-llms flags the model that can't answer (WITH PROBLEMS, LLM test failed)" bash -c "[ '$(res status)' = 'restarted WITH PROBLEMS' ] && grep -q 'LLM test failed' $D/restart/last-result.json"
check "T13 new secret value not in restart logs/results" bash -c "! grep -rq t13-secret-value $D/logs/restart-*.log $D/restart/"

if [ -n "$LLM" ]; then
log "T14: fix the config, restart with --test-llms: every model answers"
write_config "'$LLM'"
touch "$WORK/m14"; "$RESTART" --data-dir "$D" --no-session --test-llms >/dev/null
wait_result "$WORK/m14" 300; echo "    $(res status): $(res detail)"; echo "    notes: $(res notes)"
check "T14 all models answer after fixing the config" bash -c "grep -q '^restarted' <<<'$(res status)' && grep -q 'LLM test: \([0-9]*\)/\1 models answered' $D/restart/last-result.json && ! grep -q 'LLM test failed' $D/restart/last-result.json"
fi

# ---------------------------------------------------------------- T15 --build that produces no binary
log "T15: make build exits 0 but writes no amplio binary -> exit 3, nothing changed"
mkdir -p "$WORK/nobin/cmd/amplio"; printf 'build:\n\t@echo built elsewhere\n' > "$WORK/nobin/Makefile"
BEFORE=$(sha1sum < "$B/amplio"); P15=$(sj pid)
out=$("$RESTART" --data-dir "$D" --no-session --build --src "$WORK/nobin" 2>&1); rc=$?
echo "$out" | tail -1 | sed 's/^/    /'
check "T15 exit 3, binary unchanged, no .prebuild left, server untouched" bash -c "[ $rc = 3 ] && [ \"\$(sha1sum < $B/amplio)\" = '$BEFORE' ] && [ ! -e $B/amplio.prebuild ] && [ \$(python3 -c \"import json;print(json.load(open('$D/server.json'))['pid'])\") = $P15 ]"

# ---------------------------------------------------------------- T16 secrets already in the server env
log "T16: a secret-named value from the running server's env is hidden even where it is not a secret"
# T13 left T13_API_KEY=t13-secret-value-qq in the server's env.
out=$("$RESTART" --data-dir "$D" --check --set PLAIN_COPY=t13-secret-value-qq 2>&1)
check "T16 --check hides a known secret value in a non-secret --set" bash -c "grep -q 'T13_API_KEY' /proc/$(sj pid)/environ && grep -q '+ PLAIN_COPY=<redacted>' <<<\"\$0\" && ! grep -q t13-secret-value <<<\"\$0\"" "$out"

# ---------------------------------------------------------------- T17 serve process vs marked children
log "T17: the worker tracks amplio serve itself, not children that inherit the launch marker"
out=$(PYTHONDONTWRITEBYTECODE=1 python3 - "$RESTART" "t17-$PORT" <<'EOF2'
import importlib.machinery, importlib.util, os, subprocess, sys, time
mark = sys.argv[2]
loader = importlib.machinery.SourceFileLoader("ar", sys.argv[1])
spec = importlib.util.spec_from_loader("ar", loader); ar = importlib.util.module_from_spec(spec); loader.exec_module(ar)
# fake "server": argv has `serve`; it spawns a child that also says `serve` and has the marker
parent = subprocess.Popen([sys.executable, "-c",
    "import subprocess,sys,time; subprocess.Popen([sys.executable,'-c','import time; time.sleep(30)','serve']); time.sleep(30)",
    "serve"], env=dict(os.environ, AMPLIO_RESTART_LAUNCH=mark))   # marker on the server only, as the launcher does
time.sleep(1.0)
marked = ar.pids_with_env("AMPLIO_RESTART_LAUNCH", mark)
got = ar.Worker.server_pids(mark)
parent.kill()
for p in marked:
    try: os.kill(p, 9)
    except OSError: pass
print(len(marked), got == [parent.pid])
EOF2
)
echo "    marked processes / picked the parent: $out"
check "T17 two marked serve processes, only the parent counts" [ "$out" = "2 True" ]

# ---------------------------------------------------------------- T22 secrets never on disk or on a command line
log "T22: no env spec / state files left behind; the pane only ever saw a file path"
check "T22 restart dir has no launch specs or state files" bash -c "! ls $D/restart | grep -qE '^(launch-|state-)'"
check "T22 no secret value in any file under the data dir's restart/ and logs/" bash -c "! grep -rqE 't13-secret-value|s3cr3t-value|fake-example-key' $D/restart $D/logs/restart-*"
check "T22 the typed relaunch command is just a spec path (no NAME=VALUE)" bash -c "c=\$(tmux -S $SOCK capture-pane -p -J -t t -S -3000 | grep '__exec'); [ -n \"\$c\" ] && ! grep -q '=' <<<\"\$c\""

# ---------------------------------------------------------------- T18/T19 unsupported supervisors are refused
stop_server(){ local p; p=$(sj pid); [ -n "$p" ] && kill -INT "$p"; for _ in $(seq 50); do alive "$p" || break; sleep 0.2; done; }
start_with(){ ( cd "$B" && env "$@" AMPLIO_DATA_DIR=$D setsid ./amplio serve --listen 127.0.0.1:$PORT >"$WORK/sup.out" 2>&1 & ); wait_up; }
log "T18: INVOCATION_ID inherited from a terminal is not systemd management (no false refusal)"
stop_server; start_with INVOCATION_ID=0123456789abcdef
out=$("$RESTART" --data-dir "$D" --check 2>&1); rc=$?
check "T18 --check accepts it (exit 0)" [ $rc = 0 ]
if command -v systemd-run >/dev/null && systemctl --user show-environment >/dev/null 2>&1; then
  log "T18b: a server run as a systemd --user service is refused"
  # The unit gets only --setenv variables, so no model credentials: run it on the dead model.
  stop_server; UNIT=amplio-restart-test-$PORT; write_config "'$DEAD_LLM'" "$DEAD_LLM"
  systemd-run --user --quiet --unit="$UNIT" --working-directory="$B" --setenv=AMPLIO_DATA_DIR="$D" \
    "$B/amplio" serve --listen 127.0.0.1:$PORT
  if wait_up; then
    out=$("$RESTART" --data-dir "$D" --no-session 2>&1); rc=$?; echo "    rc=$rc: $(head -c 200 <<<"$out")"
    check "T18b refused (exit 1, names the unit and systemctl), server untouched" bash -c "[ $rc = 1 ] && grep -q \"systemctl --user restart $UNIT.service\" <<<\"\$0\" && kill -0 $(sj pid)" "$out"
  else
    bad "T18b the systemd unit did not start: $(journalctl --user -u "$UNIT" -n 3 --no-pager 2>&1 | tail -2)"
  fi
  systemctl --user stop "$UNIT" 2>/dev/null; systemctl --user reset-failed "$UNIT" 2>/dev/null
  for _ in $(seq 50); do [ -f "$D/server.json" ] || break; sleep 0.2; done
  if [ -n "$LLM" ]; then write_config "'$LLM'"; fi
  start_with
else
  log "T18b skipped: no systemd --user here"
fi
log "T19: a server started by \`go run\` is refused"
stop_server; cp "$(command -v sh)" "$WORK/go"
( cd "$B" && AMPLIO_DATA_DIR=$D setsid "$WORK/go" -c "./amplio serve --listen 127.0.0.1:$PORT; true" >"$WORK/sup.out" 2>&1 & ); wait_up
out=$("$RESTART" --data-dir "$D" --no-session 2>&1); rc=$?; echo "    rc=$rc: $(head -c 160 <<<"$out")"
check "T19 refused (exit 1, mentions go run), server untouched" bash -c "[ $rc = 1 ] && grep -q 'go run' <<<\"\$0\" && kill -0 $(sj pid)" "$out"

# ---------------------------------------------------------------- T20 a restart loop in the pane
log "T20: server under a shell loop in the pane: the loop restarts it; amplio-restart must not fight it"
stop_server
tmux -S "$SOCK" send-keys -t t "cd $B && while :; do AMPLIO_DATA_DIR=$D ./amplio serve --listen 127.0.0.1:$PORT; sleep 1; done" Enter
wait_up; P20=$(sj pid); touch "$WORK/m20"
"$RESTART" --data-dir "$D" --no-session --set T20_FLAG=on >/dev/null; wait_result "$WORK/m20" 120
N20=$(pgrep -fc -- "serve --listen 127.0.0.1:$PORT")
echo "    $(res status): $(res detail)  (serve processes now: $N20)"; echo "    $(res problems)"
check "T20 server back, exactly one" bash -c "grep -q '^restarted' <<<'$(res status)' && [ '$(sj pid)' != '$P20' ] && kill -0 $(sj pid) && [ $N20 = 1 ] && curl -sf http://127.0.0.1:$PORT/api/about >/dev/null"
check "T20 result says a supervisor brought it back, and names the --set it may have missed (only that)" bash -c "[ '$(res mode)' = supervisor ] && grep -q 'something other than amplio-restart' <<<\"\$0\" && grep -q 'may not have picked up --set T20_FLAG' <<<\"\$0\" && ! grep -q -- '--build' <<<\"\$0\"" "$(res problems)"
# Ctrl-C stops the server (a clean exit, so the loop goes on to its sleep); a second one ends the loop.
tmux -S "$SOCK" send-keys -t t C-c
for _ in $(seq 100); do pgrep -f -- "serve --listen 127.0.0.1:$PORT" >/dev/null || break; sleep 0.1; done
tmux -S "$SOCK" send-keys -t t C-c; sleep 1.5

# ---------------------------------------------------------------- T23 a slow server from a supervisor takes the data dir first
log "T23: a stand-in supervisor's server owns the data dir but takes 4s to come up -> wait for it, no FAILED, no rollback"
# Like a loop's next \`amplio serve\`: it takes the data-dir lock as soon as the old server lets go, and
# writes server.json (and answers) only 4s later. The relaunch dies on the lock meanwhile.
cat > "$WORK/standby.py" <<'EOF2'
import fcntl, http.server, json, os, sys, time
d, port = sys.argv[2], int(sys.argv[3])
fd = os.open(f"{d}/lock", os.O_RDWR | os.O_CREAT, 0o600)
fcntl.flock(fd, fcntl.LOCK_EX)
time.sleep(4)
class About(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_response(200); self.send_header("Content-Type", "application/json"); self.end_headers()
        self.wfile.write(b'{"commit":"standby"}')
    def log_message(self, *a): pass
srv = http.server.HTTPServer(("127.0.0.1", port), About)
with open(f"{d}/server.json", "w") as f:
    json.dump({"pid": os.getpid(), "addr": f"http://127.0.0.1:{port}", "token": "standby"}, f)
srv.serve_forever()
EOF2
start_with; PORT23=$(python3 -c 'import socket;s=socket.socket();s.bind(("127.0.0.1",0));print(s.getsockname()[1])')
( setsid python3 "$WORK/standby.py" serve "$D" "$PORT23" >"$WORK/standby.out" 2>&1 & ); sleep 0.5
SB23=$(pgrep -f "^python3 $WORK/standby.py")
cp "$B/amplio" "$B/amplio.t23" && mv "$B/amplio.t23" "$B/amplio"; rm -f "$B/amplio.failed"; SUM23=$(sha1sum < "$B/amplio")
touch "$WORK/m23"; "$RESTART" --data-dir "$D" --no-session >/dev/null; wait_result "$WORK/m23" 120
N23=$(pgrep -fc -- "serve --listen 127.0.0.1:$PORT")
echo "    $(res status): $(res detail)"; echo "    $(res problems)"
check "T23 reported as restarted by something else (supervisor), not FAILED / ROLLED BACK" bash -c "[ '$(res status)' = 'restarted WITH PROBLEMS' ] && [ '$(res mode)' = supervisor ] && [ '$(res new_pid)' = '$SB23' ] && grep -q 'owns the data dir' '$(res log)'"
check "T23 no rollback: the new binary is still in place, no .failed" bash -c "[ \"\$(sha1sum < $B/amplio)\" = '$SUM23' ] && [ ! -e $B/amplio.failed ]"
check "T23 no flags given, so none named as missed" bash -c "! grep -q 'may not have picked up' <<<\"\$0\"" "$(res problems)"
check "T23 our own relaunch is not left running" [ "$N23" = 0 ]
kill "$SB23"

# ---------------------------------------------------------------- T24-T26 small units
log "T24: a password in a URL with an empty user name (redis://:pw@host) is redacted"
out=$(PYTHONDONTWRITEBYTECODE=1 python3 - "$RESTART" <<'EOF2'
import importlib.machinery, importlib.util, sys
loader = importlib.machinery.SourceFileLoader("ar", sys.argv[1])
spec = importlib.util.spec_from_loader("ar", loader); ar = importlib.util.module_from_spec(spec); loader.exec_module(ar)
ar.seed_redactor({"REDIS_URL": "redis://:t24-redis-pw@cache:6379/0"})
print(ar.REDACT("~ REDIS_URL: redis://:t24-other-pw@cache:6379/0; pw t24-redis-pw"))
EOF2
)
echo "    $out"
check "T24 both the generic URL rule and the env value hide the password" bash -c "grep -q 'redis://:<redacted>@cache' <<<\"\$0\" && ! grep -q 't24-' <<<\"\$0\"" "$out"

log "T25: the worker recognises its saved tool result when the log path is not ASCII"
out=$(PYTHONDONTWRITEBYTECODE=1 python3 - "$RESTART" <<'EOF2'
import importlib.machinery, importlib.util, sys
loader = importlib.machinery.SourceFileLoader("ar", sys.argv[1])
spec = importlib.util.spec_from_loader("ar", loader); ar = importlib.util.module_from_spec(spec); loader.exec_module(ar)
w = ar.Worker.__new__(ar.Worker)
w.caller, w.old_info, w.notes = {"run": "r", "session": "s"}, {}, []
w.log = "/tmp/données/logs/restart-1.log"
def api(info, path, *a, **k):
    if path == "/api/runs/r":
        return {"sessions": [{"session_id": "s", "current_step": 9}]}
    return [{"event": {"type": "tool_result", "content": [{"text": "  log: " + w.log}]}}]
ar.api, ar.RESULT_WAIT = api, 3
w.wait_for_result()
print("missed" if w.notes else "seen")
EOF2
)
echo "    $(tail -1 <<<"$out")"
check "T25 tool result with a non-ASCII log path seen" [ "$(tail -1 <<<"$out")" = seen ]

log "T26: without /proc/self it says it needs Linux and does nothing"
out=$(PYTHONDONTWRITEBYTECODE=1 python3 - "$RESTART" "$D" 2>&1 <<'EOF2'
import importlib.machinery, importlib.util, os, sys
loader = importlib.machinery.SourceFileLoader("ar", sys.argv[1])
spec = importlib.util.spec_from_loader("ar", loader); ar = importlib.util.module_from_spec(spec); loader.exec_module(ar)
isdir = os.path.isdir
os.path.isdir = lambda p: False if p == "/proc/self" else isdir(p)
sys.argv = ["amplio-restart", "--data-dir", sys.argv[2], "--check"]
try:
    ar.main()
    print("rc=0")
except SystemExit as e:
    print(f"rc={e.code}")
EOF2
)
echo "    $(head -c 200 <<<"$out")"
check "T26 refused with exit 1 and a clear message" bash -c "grep -q 'needs Linux' <<<\"\$0\" && grep -q '^rc=1$' <<<\"\$0\"" "$out"

check "REAL server untouched (pid $REAL_PID, same start time)" real_untouched
echo; echo "===== $PASS passed, $FAIL failed ====="; printf '%s\n' "${RESULTS[@]}"
[ $FAIL = 0 ]
