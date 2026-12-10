# LLM Providers

Amplio resolves a model from a **spec string**:

```
<provider>[{k=v&k=v…}]:<model>[?k=v&k=v…][#nickname]
   ^          ^              ^                ^
   |          |              |                display label, never sent anywhere
   |          |              model id, plus MODEL args passed through verbatim
   |          CLIENT args: the ones amplio interprets
   registry key
```

One rule decides which side an argument goes on:

> **The block holds arguments amplio interprets. The query holds arguments
> passed through untouched.**

Note what that does *not* say: interpreted arguments frequently do reach the API
— `cache_ttl=1h` becomes Anthropic's `cache_control`, `profile=litellm` sets
several body fields. What separates them is who owns the *meaning*. The test for
a new argument: **would it still mean the same thing pointed at a different
provider?** If yes it is amplio's vocabulary and belongs in the block; if it is
the upstream API's own field name, it belongs in the query and amplio never
looks at it.

```
vertex-claude{cache_ttl=1h}:claude-opus-5?thinking.type=adaptive
openai{base_url=http://localhost:4000/v1&profile=litellm}:claude?reasoning.effort=high
vertex-gemini:gemini-3.7-flash?thinking_level=high
```

A provider with nothing to configure needs no block, which is why most specs
don't have one.

`llm.ParseSpec` (internal/llm/spec.go) is the only parser. Values are
percent-encoded where needed — `:` and `/` stay literal so URLs read normally,
but a literal `}` is `%7D` and a literal `#` is `%23`. `Spec.String()` renders a
canonical form (keys sorted, minimal escaping) for *matching* — menu lookup,
dedup, cache keys — never for display, since it may reorder what the operator
typed.

## Providers

| Prefix          | Family / backend                                 | Auth                                  |
| --------------- | ------------------------------------------------ | ------------------------------------- |
| `vertex-claude` | Claude on Vertex AI (`anthropic-sdk-go`)         | ADC + `VERTEXAI_PROJECT`/`VERTEXAI_LOCATION` |
| `claude`        | Claude direct Anthropic API (`anthropic-sdk-go`) | `ANTHROPIC_API_KEY`; no GCP |
| `vertex-gemini` | Gemini on Vertex AI (`google.golang.org/genai`)  | ADC + `VERTEXAI_PROJECT`/`VERTEXAI_LOCATION` |
| `gemini`        | Gemini Developer API (`genai`)                   | `GEMINI_API_KEY` (or `GOOGLE_API_KEY`); no GCP |
| `openai`        | **any** OpenAI-compatible `/v1/chat/completions` | `OPENAI_API_KEY` (or `{api_key_env=…}`); none for a local server |
| `openai-responses` | OpenAI-compatible `/v1/responses` | `OPENAI_API_KEY` (or `{api_key_env=…}`); none for a local server |
| `subprocess`    | out-of-process bridge over a unix socket         | whatever the bridge needs    |

All providers default to `MaxTokens` (output cap) **65536**. The Claude provider
always streams under the hood (even for blocking `Call`s) because Anthropic
rejects non-streaming requests whose `max_tokens` could exceed the 10-minute
limit.

Images a session has viewed stay in its context, and the whole context is resent
every turn. Every image is downscaled when it arrives to at most 2000 px on its
long edge and 3.75 MB (5 MB in base64). A PNG is then stored as lossless WebP
when that is smaller: the same pixels, typically a third fewer bytes for a
screenshot. Claude, Gemini and OpenAI take WebP. A provider whose server may
not converts it back to PNG for the request, again without changing a pixel
(see `webp` under
[OpenAI-compatible endpoints](#openai-compatible-endpoints-openai) and
[Bridges](#bridges)). The Claude and Gemini providers also
keep each request within the backend's image limits. Past a limit they keep the
newest images and replace each older one with a note in its tool result, so the
model can view the file again if it needs it. The limits:

| Provider | Images per request | Per image | Image bytes per request (base64) |
| --- | --- | --- | --- |
| `vertex-claude` | 600 | 10 MiB | 20 MB of the 30 MB request limit |
| `claude` (documented) | 100 | 5 MB | 20 MB of 32 MB |
| `vertex-gemini` | 3000 | — | 400 MB of the 500 MiB request limit |
| `gemini` (documented) | 3000 (of 3,600) | — | 80 MB of 100 MB |

Specs are configured in `config.toml` (`[run] llms`, `system_llm_hq`,
`system_llm_fast`) — see [config.toml](#example-configtoml).

## Thinking control

There is **no unified thinking interface** — thinking knobs differ by model
generation, so the spec args are passed through per family. The model itself
validates them, so a wrong knob returns a clear API error (e.g. opus-4-8 rejects
`thinking.type=enabled` with *"…not supported for this model. Use
thinking.type.adaptive and output_config.effort…"*).

### Claude (`vertex-claude:`)

Args are injected **verbatim** into the request body as raw JSON, using dotted
paths (so `thinking.budget_tokens` nests). Values are coerced to int → bool →
float → string. Use whatever the Anthropic API supports for that model; no
amplio code change is needed when Anthropic adds a knob.

- **Newer models — opus-4-7, opus-4-8** use *adaptive* thinking plus an effort
  level (explicit `budget_tokens` is **rejected**):

  ```
  vertex-claude:claude-opus-4-8?thinking.type=adaptive&output_config.effort=high
  ```

  `output_config.effort` ∈ `low | medium | high | xhigh | max`.

- **Older models — opus-4-6, sonnet-4-6** use *enabled* thinking with an explicit
  token budget (they also accept adaptive):

  ```
  vertex-claude:claude-opus-4-6?thinking.type=enabled&thinking.budget_tokens=2048
  ```

  `budget_tokens` must be ≥ 1024 and < `max_tokens`.

### Gemini (`vertex-gemini:` / `gemini:`)

`genai` is a typed SDK (no raw passthrough), so a **known key set** is mapped;
an unknown key fails fast at construction:

| arg                | maps to                          |
| ------------------ | -------------------------------- |
| `thinking_level`   | `ThinkingConfig.ThinkingLevel` (`minimal`, `low`, `medium`, `high`; unset = the model's own default) |
| `include_thoughts` | `ThinkingConfig.IncludeThoughts` (bool; default `true`) |
| `temperature`      | `GenerateContentConfig.Temperature` (float) |

```
vertex-gemini:gemini-3.7-flash?thinking_level=low&include_thoughts=true
```

## Verified configurations

Tested live (Vertex), single-turn **and** multi-turn with tool calls:

| spec                                                                          | thinking |
| ----------------------------------------------------------------------------- | -------- |
| `vertex-claude:claude-opus-4-8?thinking.type=adaptive&output_config.effort=high` | adaptive + effort |
| `vertex-claude:claude-opus-4-7?thinking.type=adaptive&output_config.effort=high` | adaptive + effort |
| `vertex-claude:claude-opus-4-6?thinking.type=enabled&thinking.budget_tokens=2048` | enabled + budget |
| `vertex-claude:claude-sonnet-4-6?thinking.type=enabled&thinking.budget_tokens=2048` | enabled + budget |
| `vertex-gemini:gemini-3.7-flash?thinking_level=low`                            | level |
| `vertex-gemini:gemini-3.7-flash?thinking_level=high`                           | level |
| `vertex-gemini:gemini-3.6-flash?thinking_level=medium`                         | level |
| `vertex-gemini:gemini-3.1-pro-preview?thinking_level=high`                     | level |

## OpenAI-compatible endpoints (`openai:`)

The `openai:` provider is not really "OpenAI support" — it speaks the
de-facto lingua franca of the ecosystem, so **one** provider reaches the hosted
OpenAI API, vLLM, SGLang, llama.cpp, Ollama, LM Studio, OpenRouter, DeepSeek,
Groq, Together, Fireworks, a LiteLLM proxy, or a corp gateway. Point it
somewhere with `base_url`:

```
openai:gpt-5.6?reasoning.effort=high
openai{base_url=http://localhost:4000/v1&profile=litellm}:claude
openai{base_url=http://localhost:11434/v1&profile=ollama}:qwen3:30b-a3b
```

(The model id may contain colons — the spec splits on the **first** one only.)

### Client-only args

These configure the client and are never sent in the request body, so they go in
the `{…}` block:

```
openai{base_url=http://localhost:11434/v1&profile=ollama}:qwen3.5
```

An unknown key **in the block** is an error naming what this provider accepts —
the client owns that namespace, so a typo is catchable. Keys in the query are
never validated: the server is the authority on what it accepts.

| arg | default | meaning |
| --- | --- | --- |
| `base_url` | `$OPENAI_BASE_URL`, else `https://api.openai.com/v1` | the endpoint |
| `api_key_env` | `OPENAI_API_KEY` | *which env var* holds the key, so several endpoints coexist in one config without secrets in `config.toml`. A missing key is fine for local servers |
| `profile` | `openai` if `base_url` is the default, else `generic` | preset for the three knobs below |
| `max_tokens_field` | per profile | `max_tokens` vs `max_completion_tokens` |
| `stream_usage` | per profile | send `stream_options.include_usage` |
| `webp` | per profile | send WebP images as they are. When `false`, they are converted to PNG first; set `webp=true` for a server known to take WebP |
| `capture_extras` | `false` | persist and replay non-standard per-tool extension fields (for example Gemini thought signatures in `extra_content` or LiteLLM `provider_specific_fields`); also retain message-level `provider_specific_fields` and `extra_content` for inspection |
| `max_tokens` | 65536 | output cap. Accepted by **every** provider (handled centrally), and written into whichever field the profile selects — so it can no longer collide with `max_completion_tokens` |

### Profiles

Deviations cluster by server implementation, so name your server rather than
assembling knobs. Any explicit arg overrides the preset.

A preset is a *claim about a server*, so each row says what it was checked
against. An unverified row is a guess that happens to be written down.

| profile | `stream_usage` | `max_tokens_field` | `webp` | verified against |
| --- | --- | --- | --- | --- |
| `openai` | true | `max_completion_tokens` | true | gpt-5.4-nano — rejects `max_tokens` outright; WebP per OpenAI's docs |
| `litellm` | true | `max_tokens` | false | LiteLLM proxy → Vertex (claude, gemini); images go on to whichever backend it routes to |
| `vllm` | true | `max_tokens` | true | **not verified** — assumed to match `litellm`; WebP because vLLM loads images with Pillow |
| `ollama` | true | `max_tokens` | false | ollama + qwen3.5 — accepts *and honours* `stream_options`; vision models fail on WebP (ollama#11410) |
| `generic` | false | `max_tokens` | false | n/a — deliberately minimal; some servers 400 on unknown fields |

Getting a row wrong is quiet rather than loud: `ollama` originally shipped with
`stream_usage: false`, so streamed turns reported zero tokens until it was
measured. Verify a new row with the live suite (below) before trusting it, and
prefer `generic` plus explicit args over a preset you haven't checked.

### Everything else is passthrough

Any other arg is injected into the request body via dotted paths, coerced to
its natural JSON type — the same convention as `vertex-claude`, so a
server-specific knob never needs a code change:

```
reasoning.effort=high     →  {"reasoning": {"effort": "high"}}
provider.order=cerebras   →  {"provider": {"order": "cerebras"}}   (OpenRouter routing)
max_tokens=4096           →  overrides the default output cap
```

### Known limits

- **Reasoning text is displayed, not replayed.** Text from `reasoning_content`
  or `reasoning` is surfaced as the agent's Thoughts, but is not echoed back as
  an assistant reasoning field on later turns. Opaque per-tool metadata needed
  for reasoning continuity *can* be preserved: `capture_extras=true` captures
  fields such as Google Gemini `extra_content.google.thought_signature` and
  LiteLLM `provider_specific_fields.thought_signature`, then replays them on the
  corresponding tool call after persistence. The native `vertex-claude` /
  `vertex-gemini` paths continue to handle their richer reasoning state
  natively.
- **Images on tool results** are re-emitted as a following `user` turn, because
  a `tool` message must carry a plain string.
- **Azure OpenAI is not supported here** — it needs `api-version`, an `api-key`
  header and deployment names in the path. Point `base_url` at a LiteLLM proxy,
  which speaks Azure.

### Verifying a new server

The test corpus under `internal/llm/openai/testdata/` holds **real captures**
(currently four genuinely different dialects: OpenAI splits tool arguments
mid-KEY, LiteLLM→Claude splits mid-value, LiteLLM→Gemini sends whole calls, and
ollama sends whole calls while repeating `role` on every frame and putting
reasoning under `reasoning`). Before trusting a new server, run the live suite
against it:

```bash
AMPLIO_OPENAI_TEST_BASE_URL=http://localhost:4000/v1 \
AMPLIO_OPENAI_TEST_MODEL=claude \
AMPLIO_OPENAI_TEST_PROFILE=litellm \
  make test-integration
```

It exercises a plain call, parallel tool calls over a live stream, and a
tool-result round trip — the three shapes where servers actually diverge. If it
passes, capture its SSE and add it to `testdata/` so the dialect stays pinned.

## OpenAI Responses (`openai-responses:`)

Use `openai-responses:` for an endpoint that implements `POST /v1/responses`.
The `openai:` prefix uses Chat Completions.

```
openai-responses:gpt-5.6?reasoning.effort=high
openai-responses{base_url=https://api.minimax.io/v1&api_key_env=MINIMAX_API_KEY}:MiniMax-M4?reasoning.effort=max
```

| Client arg | Default | Meaning |
| --- | --- | --- |
| `base_url` | `$OPENAI_BASE_URL` or `https://api.openai.com/v1` | Base URL, before `/responses` |
| `api_key_env` | `OPENAI_API_KEY` | Environment variable holding the bearer key |
| `profile` | `openai` for the hosted URL, otherwise `generic` | Same profile names as `openai:` |
| `webp` | `true` for `openai` and `vllm` profiles | Send WebP images directly. Other profiles convert them to PNG |
| `tool_strict` | `false` | Request strict function schema validation |
| `max_tokens` | `65536` | Output cap, sent as `max_output_tokens` |

Set the output cap with `max_tokens` in the client block. `max_output_tokens`
in the query is rejected. Other model options, such as `reasoning.effort`, go in
the query. Effort values depend on the model.

Requests are stateless: `store` is false, and each turn sends the full
conversation. Reasoning the model returns is saved with the session and sent
back on later turns, but only to the same endpoint, model, and `api_key_env`
name it came from. If any of those changes, the saved reasoning is left out and
the conversation continues from its visible history. No key value is stored.

If the server rejects saved reasoning with `invalid_encrypted_content` before
any output, the request is sent once more without it. Reasoning from earlier
turns in that conversation is not sent again; the resent turn's reasoning is.
A rate-limit, overload, or server error reported inside the stream before any output
is retried once.

`store=true`, `previous_response_id`, and background execution are rejected.

For tool use with `gpt-6-luna`, use `openai-responses:`. On `openai:`, function
tools need `reasoning_effort=none`; the server enforces this.

## Bridges

A **bridge** is any process that speaks amplio's own NDJSON protocol
(`internal/llm/bridge`), which lets amplio use a backend it cannot link in —
another API family, an internal service, a model on a machine that holds the
credentials. The bridge can be written in any language; `bridges/bridge.py` is a
stdlib-only reference with an `echo` backend, and
[bridges/README.md](../../bridges/README.md) documents the protocol.

There are two modes, differing in who owns the process: `subprocess:` — 
amplio owns the process, e.g.

```
subprocess{bin=/path/to/bridge.py}:echo-model?backend=echo
```

Amplio spawns the bridge and manages its lifecycle: one long-lived process per
spec (reused across runs), crash-restart with a one-shot retry, health-poll
readiness, graceful reap on exit (plus `Pdeathsig` on Linux). Its stdout/stderr
go to the log at debug level, and its **last 50 stderr lines are quoted in the
error** when it fails to start or exits unexpectedly — otherwise that diagnosis
is invisible at the default log level.

`bin=` and `webp=` (below) are the only client args. The rest of the spec —
client block and query alike — is forwarded verbatim to the bridge as
`$AMPLIO_BRIDGE_SPEC`, because
from amplio's side a bridge is opaque: we cannot know which of its knobs
configure the client and which configure the model. That whole spec is also the
reuse key, so two specs differing in any argument get their own process.

`bridge:` — amplio dials a server, e.g.

```
bridge{url=http://127.0.0.1:26760}:model-name?temperature=0.2
bridge{url=unix:///tmp/bridge.sock}:model-name
```

Amplio makes requests to a bridge someone else is running. The underlying
protocol is the same for `bridge` and `subprocess` modes.

Both modes send images as they are stored, which includes WebP. An amplio at
the far end converts them to PNG itself if its own model's server needs that.
For a bridge that cannot take WebP, add `webp=false` to the client block, e.g.
`bridge{url=…&webp=false}:model-name`, and amplio sends PNG instead.



## Sub-agents on another model

A run's model is the one picked when it starts, and by default every sub-agent
runs on its parent's. `spawn_agent` takes an optional `model` to start one on
another, so a single run can mix models: for example, chat on Claude, workers
on Gemini and a verifier on GPT. Agents don't choose a model on their own. They
set one when the task asks for it, so you name the models in the prompt:

> Spawn the workers with model `#flash` and the verifier with model
> `openai:gpt-6`.

`model` takes either of two forms:

- **A name from the model menu** (`[run] llms` plus models added in the UI): a
  `#nickname`, with or without the `#`, or the short label the picker shows.
  The sub-agent gets that entry exactly as configured, including its client
  block and model args.
- **Any full spec**, which runs exactly as written. It doesn't need to be on the
  menu, and a spec that matches a menu entry's provider and model doesn't take
  that entry's args.

A sub-agent passes its model on to its own sub-agents, so `#flash` covers the
whole subtree below that worker. A spec that doesn't parse, or whose provider
can't be built (for example, missing credentials), fails the spawn with the
reason, rather than falling back to the parent's model. A model name the
provider rejects shows up on the sub-agent's first call, which crashes it and
reports to the parent.

The session records its model in its metadata. A revived session keeps that
model even if it has since been taken off the menu. The run's session tree
marks a sub-agent whose model differs from its parent's.

## Example config.toml

```toml
system_llm_hq   = "vertex-claude:claude-opus-4-8?thinking.type=adaptive&output_config.effort=high"
system_llm_fast = "vertex-gemini:gemini-3.5-flash?thinking_level=minimal"  # least thinking = fastest

[run]
llms = [
  "vertex-claude{cache_ttl=1h}:claude-opus-4-8?thinking.type=adaptive&output_config.effort=high",
  "vertex-claude:claude-opus-4-6?thinking.type=enabled&thinking.budget_tokens=4096",
  "vertex-gemini:gemini-3.1-pro-preview?thinking_level=high",
]
```

## Embedding providers

Recall (skill + lesson similarity search) uses a text embedder, configured
separately via `embed_model` (or `--embed-model` / `$AMPLIO_EMBED_MODEL`). 
The spec mirrors the LLM convention: `<backend>:<model>`. Two bare values are
reserved: `local`, the built-in embedder (below), and `none`, which turns
recall off.

`createEmbedder` (cmd/amplio) splits on the first `:` to pick the backend. Any
other bare model name with no `:` defaults to the `vertex` backend (back-compat
with older `embed_model` values).

| Backend  | Family / backend                            | Auth                                           |
| -------- | ------------------------------------------- | ---------------------------------------------- |
| `vertex` | Vertex AI embeddings (`google.golang.org/genai`) | ADC + `VERTEXAI_PROJECT`/`VERTEXAI_LOCATION` |
| `gemini` | Gemini Developer API embeddings (`genai`)   | `GEMINI_API_KEY` (or `GOOGLE_API_KEY`); no GCP |
| `openai` | **any** OpenAI-compatible `/v1/embeddings`  | `OPENAI_API_KEY` (or `{api_key_env=…}`); none for a local server |
| `local`  | built into the binary (no `:<model>` part)   | none |

The `openai` backend takes the same `base_url` / `api_key_env` args as the chat
provider, which is what lets a **self-hosted** deployment use recall at all:

```toml
embed_model = "openai{base_url=http://localhost:4000/v1}:text-embedding-005"
```

Note the cache-key subtlety: the same model name at a different endpoint is a
different embedding space, so a non-default `base_url` contributes a short hash
to the cache key (`openai_text-embedding-005@a4843d`). Vectors from two servers
can never collide.

**Model availability differs by backend.** For example `text-embedding-005` is
Vertex-only, while `gemini-embedding-001` is available on both. Anthropic has no
embedding models, so there is no `claude` embedder backend.

The resolved `<backend>_<model>` is the **cache key** for stored vectors
(skills + lessons). If `embed_model` is unset, recall uses `local`; if an API
embedder cannot be created, recall falls back to `local` with a warning
([configuration](configuration.md#recall-skills-and-lessons)).

```toml
embed_model = "vertex:text-embedding-005"   # or: gemini:gemini-embedding-001, local, none
```

### The local embedder

`local` is a static embedding model compiled into the binary: the MIT-licensed
[potion-base-32M](https://huggingface.co/minishlab/potion-base-32M), reduced to
256 dimensions and stored as int8. A text's vector is the average of its word
pieces' rows, so embedding takes microseconds and needs no network. Its scores
are combined with a keyword (BM25) score, which catches literal matches the
embedding misses.

The table adds about 17 MB to the binary. `make build` downloads the pinned
model once (cached under `${XDG_CACHE_HOME:-~/.cache}/amplio/localembed`),
verifies its checksum and derives the table; a failure stops the build and names
the opt-out, `make build LOCAL_EMBED=0`. Without the table, `local` ranks by
BM25 alone.
