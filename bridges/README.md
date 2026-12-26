# amplio LLM bridges

A **bridge** is any process that speaks the NDJSON protocol below over HTTP. It
lets amplio reach model backends whose SDKs can't (or shouldn't) be linked into
the main binary — e.g. corp-only APIs — without importing their dependencies.
Because the protocol carries amplio's own request and response types (including
`provider_extra`, which is where thinking signatures live), nothing is lost in
translation the way it would be through a foreign schema.

Transports differ only in **who owns the bridge process**. Today: `subprocess:`,
where amplio spawns it and talks over a private unix socket.

```
amplio (Go)  ──spawn──▶  bridge (any language)  ──▶  model backend
  └──── HTTP/NDJSON over a unix socket ────┘
```

## Spec form

```
--llm 'subprocess{bin=/path/to/bridge}:MODEL[?k=v...]'
```

- `bin=` is the bridge executable (it is `exec`'d with `--socket <path>`), and
  the model position is the model — so a spec says which model it is wherever it
  is displayed.
- The rest of the spec is forwarded to the bridge via the `AMPLIO_BRIDGE_SPEC`
  env var (urlencoded) with `model=` always included, and is part of the **reuse
  key**: identical specs share one long-lived subprocess; distinct specs each get
  their own. `bin=` is amplio's and is never forwarded.
- `max_tokens=` is a *client* arg handled by amplio itself, so it is not
  forwarded in the spec — it arrives on every request as the wire field of the
  same name, and two specs differing only in the cap share one subprocess.

Requests carry `X-Amplio-Bridge-Protocol: 1`. A bridge may ignore it; when the
protocol changes incompatibly the number does too, so a bridge that checks it can
fail loudly instead of misreading a payload.

A bridge must **ignore unknown fields and unknown NDJSON line types** — that is
what lets the protocol grow (a keepalive `{"type":"ping"}`, a new request field)
without a flag day between two separately built programs.

Process lifecycle is managed by amplio: it spawns lazily on first use, reuses the
process across runs/goroutines, restarts it on crash (with a one-shot retry of
the in-flight request), and reaps it on exit (plus `Pdeathsig` on Linux so a
bridge never outlives a crashed amplio).

## Protocol (what a bridge must implement)

HTTP/1.0 or 1.1 over the Unix socket given by `--socket`:

### `GET /health` → `200`
Return 200 once you are ready to serve. amplio polls this on startup (up to 15s).

### `POST /generate` → NDJSON stream
Request body (JSON):

```json
{
  "model": "gemini-...",          // the real model id (the spec's model position)
  "max_tokens": 65536,
  "temperature": null,            // or a float
  "system_prompt": "",            // usually empty; system arrives as role:"system" messages
  "messages": [
    {"role": "system|user|assistant|tool_result",
     "content": "...",
     "tool_calls": [{"id": "...", "name": "...", "arguments": "{json}"}],  // assistant
     "tool_call_id": "...",                                                 // tool_result
     "is_error": false,
     "attachments": [{"mime_type": "image/webp", "base64_data": "..."}],  // or image/png, image/jpeg, ...
     "provider_extra": {}          // opaque round-tripped cargo (e.g. thought signatures)
    }
  ],
  "tools": [{"name": "...", "description": "...", "schema": {json schema}}],
  "disable_tool_calls": true      // optional, omitted when false: make no tool call this turn
}
```

Respond `200` with `Content-Type: application/x-ndjson` and write one JSON object
per line:

```jsonc
{"type":"delta","text":"partial answer"}            // any subset of fields:
{"type":"delta","thoughts":"partial reasoning"}
{"type":"delta","tool_call_start":{"id":"c1","name":"foo"}}
{"type":"delta","tool_call_delta":{"id":"c1","arguments_delta":"{\"x\":"}}
// ... then exactly one terminator:
{"type":"final","response":{
   "content":"full answer","thoughts":"full reasoning",
   "tool_calls":[{"id":"c1","name":"foo","arguments":"{\"x\":1}"}],
   "usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3,
            "cache_read_tokens":0,"cache_write_tokens":0},
   "stop_reason":"end_turn",
   "stop_message":"",            // optional: the backend's detail on why it stopped
   "refusal":{"category":"...","explanation":"..."},  // ONLY when the model declined
   "provider_extra":{}
}}
// or, on failure:
{"type":"error","error":"message"}
```

Notes:
- Relay a backend failure's text verbatim in `error`. amplio retries transient
  ones itself, up to 4 attempts with backoff, when the message carries a gRPC
  status such as `UNAVAILABLE`, `DEADLINE_EXCEEDED` or `RESOURCE_EXHAUSTED`, a
  `(code 5xx)` / `(code 429)` suffix, "no capacity", "overloaded" or "no first
  token within". A streaming request is retried only if the error comes before
  the first delta. Context-window overflow text ("too long", "exceeds the
  maximum", ...) is never retried: amplio compacts the conversation instead.
- Deltas are for live UI only; the **`final.response` is authoritative** (amplio's
  blocking `Call` ignores deltas and returns `final.response`; `Stream` yields
  deltas and exposes `final.response` afterward). A bridge that doesn't stream may
  emit just the single `final` line.
- `provider_extra` keys must be bridge-namespaced (e.g. `beyond.fc_sigs_b64`).
  amplio persists it on the assistant turn and replays it on the next request's
  matching assistant message, so a bridge can round-trip opaque per-turn state
  (like thought signatures).
- Set `refusal` only when the backend declined to answer (safety classifier,
  content filter, blocked prompt); its presence is what marks the turn as refused.
  Both fields are strings carried verbatim, `""` when the backend gave none (an
  omitted field reads as `""`): `category` is the backend's policy label,
  `explanation` human-readable text. amplio persists it on the assistant turn
  for diagnosis and never replays it.
- `disable_tool_calls` keeps `tools` declared (they match the tool calls already
  in `messages`) but asks for an answer without calling any, e.g. the backend's
  `tool_choice: none`. amplio sends it on a forced final turn; a bridge that
  cannot express it may ignore it.
- Images arrive as `attachments`, often as `image/webp`: amplio stores a PNG as
  lossless WebP when that is smaller. A bridge whose backend cannot take WebP
  should convert them, or be given `webp=false` in the spec's client block
  (`subprocess{bin=…&webp=false}:MODEL`), which makes amplio send PNG instead.
- Stream NDJSON incrementally (flush each line). With HTTP/1.0 the stream ends on
  connection close after the `final` line.

### `POST /limits` → JSON (optional)
Request body: `{"model": "..."}`, the model as `/generate` gets it. Respond `200`
with the limits the model's backend puts on the images of one request, sizes in
base64 bytes, `0` or absent meaning no limit on that measure:

```json
{"model": "...",
 "image_limits": {"max_images": 600, "max_image_bytes": 10485760, "max_total_bytes": 20000000}}
```

amplio asks once per model, on its first request that carries an image, and
from then on fits each request's images to these limits before sending it, as
its own Claude and Gemini providers do: an image over `max_image_bytes` is
dropped, and past the other two limits the newest images are kept. Each dropped
image is replaced by a short note in its message's `content`. The cut depends
only on the history, so consecutive requests keep sharing their prefix (and its
prompt cache). An amplio lending a model answers with the limits its provider
enforces, `max_total_bytes` capped at what fits its own request limit.

A bridge that does not implement this answers `404` (`405` and `501` count
too), or omits `image_limits`. amplio then sends at most 192 MiB of images per
request, which fits the 256 MiB request limit of an amplio at the far end. Any
other failure, a transport error or another status, is not remembered: that
request gets the same 192 MiB and the next one asks again.

## Reference implementation (this repo)

`bridge.py` is a stdlib-only, dependency-free reference: the protocol server plus
an **`echo`** backend (echoes the last user/tool message). It's used by amplio's
tests (via the equivalent Go `cmd/bridgemock`) and for cross-language smoke
testing — and it's a copy-paste starting point for a real bridge in any language.

```bash
amplio ... --llm 'subprocess{bin='"$PWD"'/bridges/bridge.py}:echo-model?backend=echo'
```
