// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package gemini implements llm.Provider for Gemini models via the unified
// google.golang.org/genai SDK, on either the Vertex AI backend (ADC +
// VERTEXAI_PROJECT/LOCATION) or the Gemini Developer API backend (GEMINI_API_KEY).
package gemini

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	mrand "math/rand/v2"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"amplio/internal/llm"

	"google.golang.org/genai"
)

// Provider-namespaced ProviderExtra keys for the thought signatures Gemini
// returns, replayed on the next request so the model can resume its chain of
// thought. The signature rides the LAST part of a turn, which is a tool call
// when the model calls one and the text otherwise — hence two keys:
//
//	sigKey     []string of base64 blobs, index-aligned to the turn's tool calls
//	textSigKey one base64 blob for the turn's text part
const (
	sigKey     = "gemini.fc_sigs_b64"
	textSigKey = "gemini.text_sig_b64"
)

// maxAttempts is the total number of tries (1 initial + retries) for a
// transient-failing generate call. The genai SDK does NOT retry content
// generation (its only retry loop is the file-upload path), so we implement
// this ourselves. 5 attempts to ride out shared-fleet overload blips
// (429 RESOURCE_EXHAUSTED / PREFILL_QUEUE_OVERLOADED, 503 UNAVAILABLE).
const maxAttempts = 5

// baseRetryDelay is the first backoff; it doubles each attempt (capped) with
// jitter. A var so tests can zero it out.
var baseRetryDelay = 1 * time.Second

const maxRetryDelay = 20 * time.Second

// isTransient reports whether a generate error is a retryable backend overload /
// availability blip rather than a caller error. Matches on the SDK's structured
// APIError.Code (429 / 5xx) first, then falls back to string signatures for
// overload markers and bare connection errors that never carried an HTTP status.
// Deliberately does NOT retry 400/401/403/404 (bad request, auth, not found) or
// context-window overflow — those must fail fast (the eventloop's reactive
// compaction depends on the overflow error surfacing).
func isTransient(err error) bool {
	if err == nil {
		return false
	}
	var apiErr genai.APIError
	if errors.As(err, &apiErr) {
		if apiErr.Code == 429 || (apiErr.Code >= 500 && apiErr.Code <= 599) {
			return true
		}
		// A structured non-transient status (400/401/403/404, etc.) is
		// authoritative — don't second-guess it via string matching.
		if apiErr.Code != 0 {
			return false
		}
	}
	s := err.Error()
	for _, sig := range []string{
		"RESOURCE_EXHAUSTED",
		"UNAVAILABLE",
		"PREFILL_QUEUE_OVERLOADED",
		"Overloaded",
		"overloaded",
		"connection reset",
		"connection refused",
		"EOF",
	} {
		if strings.Contains(s, sig) {
			return true
		}
	}
	return false
}

// retryDelay returns the backoff before the given (1-based) retry: exponential
// from baseRetryDelay, doubling, capped at maxRetryDelay, with BOUNDED jitter —
// the wait is 75%-100% of the target (matching the Anthropic SDK's strategy).
// Bounded (rather than full 0..delay) jitter still de-correlates concurrent
// clients but guarantees every retry actually waits a meaningful amount, so a
// retry never fires near-instantly back into an overloaded fleet.
func retryDelay(attempt int) time.Duration {
	d := baseRetryDelay << (attempt - 1)
	// Clamp to max on overflow (shift wrapped negative) or when exceeded. A
	// legitimately-zero base (tests) must stay zero, so only treat NEGATIVE as
	// overflow, not <= 0.
	if d > maxRetryDelay || d < 0 {
		d = maxRetryDelay
	}
	if d == 0 {
		return 0
	}
	// 75%-100% of d: fixed 75% floor + up to 25% jitter.
	quarter := int64(d) / 4
	//nolint:gosec // retry-backoff jitter, not a security context; math/rand is correct.
	return time.Duration(int64(d) - quarter + mrand.Int64N(quarter+1))
}

// withRetry runs fn, retrying transient failures (see isTransient) up to
// maxAttempts with jittered exponential backoff, honoring ctx cancellation.
// Non-transient failures return immediately so real errors aren't masked.
func withRetry[T any](ctx context.Context, fn func() (T, error)) (T, error) {
	var zero T
	var out T
	var err error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		out, err = fn()
		if err == nil || !isTransient(err) {
			return out, err
		}
		if attempt == maxAttempts {
			break
		}
		select {
		case <-ctx.Done():
			return zero, ctx.Err()
		case <-time.After(retryDelay(attempt)):
		}
	}
	return out, err
}

type provider struct {
	client    *genai.Client
	model     string
	maxTokens int
	cfg       geminiArgs // thinking/temperature overrides from the spec args
	// imageLimits are the backend's request limits on images, enforced on every
	// request (see build).
	imageLimits llm.ImageLimits
}

// vertexImageLimits are Vertex AI's limits for Gemini as measured on
// gemini-3.8-flash and gemini-4-argon (breaking one is a 400): 3000 images
// ("it has 3001 image files but the model only supports up to 3000") and a
// 524,288,000-byte request body, base64 images included ("Request payload size
// exceeds the limit: 524288000 bytes."), the same for generateContent and
// streamGenerateContent. The documented 7 MB per inline image is not enforced (a
// 393 MB image was accepted). Images get 400 MB of the request, leaving 100+ MB
// for text.
var vertexImageLimits = llm.ImageLimits{MaxImages: 3000, MaxTotalBytes: 400_000_000}

// apiImageLimits are the Gemini Developer API's documented limits, unmeasured:
// 3,600 images per request and 100 MB of base64 inline data per request.
var apiImageLimits = llm.ImageLimits{MaxImages: 3000, MaxTotalBytes: 80_000_000}

// geminiArgs holds the genai-typed knobs parsed from spec `?k=v` args. genai is
// a typed struct (no raw passthrough like Anthropic), so we map a known key set.
type geminiArgs struct {
	thinkingLevel   *genai.ThinkingLevel
	includeThoughts *bool
	temperature     *float32
}

// thinkingLevels is the vocabulary, not a per-model table. Validate the spelling;
// let the API reject a combination it does not support.
var thinkingLevels = map[string]genai.ThinkingLevel{
	"minimal": genai.ThinkingLevelMinimal,
	"low":     genai.ThinkingLevelLow,
	"medium":  genai.ThinkingLevelMedium,
	"high":    genai.ThinkingLevelHigh,
	"xhigh":   genai.ThinkingLevelXhigh,
}

// parseGeminiArgs maps spec args to typed knobs, erroring on unknown keys (so a
// typo fails fast rather than being silently ignored).
func parseGeminiArgs(args url.Values) (geminiArgs, error) {
	var g geminiArgs
	for k := range args {
		v := args.Get(k)
		switch k {
		case "thinking_level":
			lvl, ok := thinkingLevels[strings.ToLower(v)]
			if !ok {
				return g, fmt.Errorf("gemini arg thinking_level=%q: want minimal, low, medium, high or xhigh", v)
			}
			g.thinkingLevel = &lvl
		case "thinking_budget":
			// Kept as an explicit case purely to say what to do instead: falling
			// through to the default would report it as an unknown key, which is
			// true and useless. Gemini 3 replaced the budget with discrete levels
			// and rejects the two together; Gemini 2.5, the only generation that
			// took a budget, is on its way out.
			return g, fmt.Errorf("gemini arg thinking_budget was removed: Gemini 3+ uses " +
				"thinking_level=minimal|low|medium|high|xhigh")
		case "include_thoughts":
			b, err := strconv.ParseBool(v)
			if err != nil {
				return g, fmt.Errorf("gemini arg include_thoughts=%q: %w", v, err)
			}
			g.includeThoughts = &b
		case "temperature":
			f, err := strconv.ParseFloat(v, 32)
			if err != nil {
				return g, fmt.Errorf("gemini arg temperature=%q: %w", v, err)
			}
			t := float32(f)
			g.temperature = &t
		default:
			return g, fmt.Errorf("unknown gemini spec arg %q (supported: thinking_level, include_thoughts, temperature)", k)
		}
	}
	return g, nil
}

// vertexClientConfig is the Vertex AI client config for project and location.
// It pins v1beta1, genai's Vertex default, where continuation tokens are served,
// so GOOGLE_GENAI_API_VERSION (meant for the Developer API, e.g. v1beta) cannot
// move it.
func vertexClientConfig(project, location string) *genai.ClientConfig {
	return &genai.ClientConfig{
		Backend:     genai.BackendVertexAI,
		Project:     project,
		Location:    location,
		HTTPOptions: genai.HTTPOptions{APIVersion: "v1beta1"},
	}
}

// NewVertex builds a Gemini provider on the Vertex AI backend, reusing
// VERTEXAI_PROJECT / VERTEXAI_LOCATION + ADC (the same auth as the embedder and
// the Claude provider). args are spec `?k=v` thinking/temperature overrides.
func NewVertex(model string, maxTokens int, _, args url.Values) (llm.Provider, error) {
	g, err := parseGeminiArgs(args)
	if err != nil {
		return nil, err
	}
	project := os.Getenv("VERTEXAI_PROJECT")
	if project == "" {
		return nil, fmt.Errorf("VERTEXAI_PROJECT not set")
	}
	location := os.Getenv("VERTEXAI_LOCATION")
	if location == "" {
		location = "us-central1"
	}
	client, err := genai.NewClient(context.Background(), vertexClientConfig(project, location))
	if err != nil {
		return nil, fmt.Errorf("gemini vertex client: %w", err)
	}
	return &provider{client: client, model: model, maxTokens: maxTokens, cfg: g, imageLimits: vertexImageLimits}, nil
}

// NewAPIKey builds a Gemini provider on the Developer API backend using
// GEMINI_API_KEY (falling back to GOOGLE_API_KEY) — the no-GCP, OSS-friendly path.
func NewAPIKey(model string, maxTokens int, _, args url.Values) (llm.Provider, error) {
	g, err := parseGeminiArgs(args)
	if err != nil {
		return nil, err
	}
	key := os.Getenv("GEMINI_API_KEY")
	if key == "" {
		key = os.Getenv("GOOGLE_API_KEY")
	}
	if key == "" {
		return nil, fmt.Errorf("GEMINI_API_KEY not set")
	}
	client, err := genai.NewClient(context.Background(), &genai.ClientConfig{
		Backend: genai.BackendGeminiAPI,
		APIKey:  key,
	})
	if err != nil {
		return nil, fmt.Errorf("gemini api client: %w", err)
	}
	return &provider{client: client, model: model, maxTokens: maxTokens, cfg: g, imageLimits: apiImageLimits}, nil
}

func (p *provider) ModelID() string { return p.model }
func (p *provider) MaxTokens() int  { return p.maxTokens }

var _ llm.ImageLimiter = (*provider)(nil)

// ImageLimits are the limits build fits each request's images to.
func (p *provider) ImageLimits(context.Context) (llm.ImageLimits, error) { return p.imageLimits, nil }

func (p *provider) Call(ctx context.Context, req llm.Request) (*llm.Response, error) {
	contents, config, err := p.build(req)
	if err != nil {
		return nil, err
	}
	requestedMax := config.MaxOutputTokens
	activeCfg := config
	var acc respAcc
	hops := 0
	budgetHops := 0
	required := true

	for {
		hops++
		resp, err := withRetry(ctx, func() (*genai.GenerateContentResponse, error) {
			return p.client.Models.GenerateContent(ctx, p.model, contents, activeCfg)
		})
		if err != nil {
			if hops > 1 && !required && ctx.Err() == nil {
				// Best-effort MAX_TOKENS continuation failed; return what we already have.
				return acc.response(), nil
			}
			if hops > 1 {
				return nil, fmt.Errorf("gemini call continuation hop %d: %w", hops, err)
			}
			return nil, fmt.Errorf("gemini call: %w", err)
		}
		acc.add(resp)

		action, contErr := nextContinuationAction(&acc, requestedMax, activeCfg.MaxOutputTokens, hops, budgetHops)
		if contErr != nil {
			return nil, contErr
		}
		if !action.follow {
			return acc.response(), nil
		}
		acc.beginNextHop()
		required = action.required
		if action.incrementedBudget {
			budgetHops++
		}
		activeCfg = cloneConfigForContinuation(activeCfg, action.nextMaxOutput, action.token)
	}
}

type primedStream struct {
	next  func() (*genai.GenerateContentResponse, error, bool)
	stop  func()
	first *genai.GenerateContentResponse
	ok    bool
}

func (p *provider) openStreamHop(ctx context.Context, contents []*genai.Content, config *genai.GenerateContentConfig) (primedStream, error) {
	// Retry transient overloads at STREAM ESTABLISHMENT only. A genai stream
	// surfaces its errors lazily through the iterator, and the first pull is
	// where an overload/unavailable shows up (before any tokens). We pull that
	// first chunk inside the retry loop; on a transient error we discard the
	// dead iterator and re-establish. Once the first chunk is in hand, tokens
	// have (potentially) started flowing, so we never retry past it — that would
	// risk double-emitting text.
	return withRetry(ctx, func() (primedStream, error) {
		next, stop := iter.Pull2(p.client.Models.GenerateContentStream(ctx, p.model, contents, config))
		resp, err, ok := next()
		if err != nil {
			stop() // drop the dead iterator before a possible retry
			return primedStream{}, err
		}
		return primedStream{next: next, stop: stop, first: resp, ok: ok}, nil
	})
}

func (p *provider) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	contents, config, err := p.build(req)
	if err != nil {
		return nil, err
	}
	ps, err := p.openStreamHop(ctx, contents, config)
	if err != nil {
		return nil, fmt.Errorf("gemini stream: %w", err)
	}
	return &geminiStream{
		ctx:          ctx,
		provider:     p,
		contents:     contents,
		activeCfg:    config,
		requestedMax: config.MaxOutputTokens,
		hops:         1,
		hopRequired:  true,
		next:         ps.next,
		stop:         ps.stop,
		first:        ps.first,
		hasFirst:     ps.ok,
	}, nil
}

func (p *provider) build(req llm.Request) ([]*genai.Content, *genai.GenerateContentConfig, error) {
	// The whole history is resent every turn, so images over a limit would fail
	// this request and every one after it: replace such images with a note.
	msgs, omitted := llm.FitImages(req.Messages, p.imageLimits)
	if omitted > 0 {
		slog.Info("gemini: omitted images to fit the request limits",
			"model", p.model, "session", req.SessionID, "omitted", omitted)
	}
	contents, err := convertMessages(msgs)
	if err != nil {
		return nil, nil, err
	}
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = p.maxTokens
	}
	// Thinking defaults to on (IncludeThoughts) so thoughts surface; spec args
	// override the level / inclusion. No level set = the model's own default
	// (MEDIUM on 3.7 Flash, HIGH on the Pro models).
	thinking := &genai.ThinkingConfig{IncludeThoughts: true}
	if p.cfg.includeThoughts != nil {
		thinking.IncludeThoughts = *p.cfg.includeThoughts
	}
	if p.cfg.thinkingLevel != nil {
		thinking.ThinkingLevel = *p.cfg.thinkingLevel
	}
	config := &genai.GenerateContentConfig{
		//nolint:gosec // maxTokens is a small provider-controlled output cap.
		MaxOutputTokens: int32(maxTokens),
		ThinkingConfig:  thinking,
		// Call and Stream follow continuations themselves. genai's own loop
		// (on by default) has no hop cap or MAX_TOKENS budget extension, would
		// restart from hop 1 on every retry, and sums prompt tokens across hops.
		AutomaticContinuation: genai.Ptr(false),
	}
	if req.SystemPrompt != "" {
		config.SystemInstruction = &genai.Content{Parts: []*genai.Part{{Text: req.SystemPrompt}}}
	}
	// Temperature: explicit per-request wins, else the spec arg default.
	if req.Temperature != nil {
		t := float32(*req.Temperature)
		config.Temperature = &t
	} else if p.cfg.temperature != nil {
		config.Temperature = p.cfg.temperature
	}
	if len(req.Tools) > 0 {
		config.Tools = convertTools(req.Tools)
		if req.DisableToolCalls {
			config.ToolConfig = &genai.ToolConfig{FunctionCallingConfig: &genai.FunctionCallingConfig{
				Mode: genai.FunctionCallingConfigModeNone,
			}}
		}
	}
	return contents, config, nil
}

func convertTools(tools []llm.ToolDef) []*genai.Tool {
	decls := make([]*genai.FunctionDeclaration, 0, len(tools))
	for _, t := range tools {
		decl := &genai.FunctionDeclaration{Name: t.Name, Description: t.Description}
		if len(t.Schema) > 0 {
			// Pass the raw JSON Schema straight through (mutually exclusive with
			// Parameters); genai forwards it as parametersJsonSchema.
			var schema any
			if err := json.Unmarshal(t.Schema, &schema); err == nil {
				decl.ParametersJsonSchema = schema
			}
		}
		decls = append(decls, decl)
	}
	return []*genai.Tool{{FunctionDeclarations: decls}}
}

func convertMessages(msgs []llm.Message) ([]*genai.Content, error) {
	var out []*genai.Content
	// Gemini's FunctionResponse requires the function NAME, but tool-result
	// messages only carry the call ID; track id->name from assistant turns.
	names := map[string]string{}
	for i := 0; i < len(msgs); i++ {
		m := msgs[i]
		switch m.Role {
		case llm.RoleSystem:
			// Gemini has no mid-conversation system role → fold into a user turn.
			out = append(out, &genai.Content{Role: "user", Parts: []*genai.Part{{Text: m.Content}}})
		case llm.RoleUser:
			var parts []*genai.Part
			if m.Content != "" {
				parts = append(parts, &genai.Part{Text: m.Content})
			}
			parts = appendImageParts(parts, m.Attachments)
			if len(parts) == 0 {
				parts = append(parts, &genai.Part{Text: ""})
			}
			out = append(out, &genai.Content{Role: "user", Parts: parts})
		case llm.RoleAssistant:
			sigs := decodeSigs(m.ProviderExtra)
			var parts []*genai.Part
			if m.Content != "" {
				text := &genai.Part{Text: m.Content}
				if raw, err := base64.StdEncoding.DecodeString(decodeTextSig(m.ProviderExtra)); err == nil {
					text.ThoughtSignature = raw
				}
				parts = append(parts, text)
			}
			for i, tc := range m.ToolCalls {
				names[tc.ID] = tc.Name
				args, err := argsToMap(tc.Arguments)
				if err != nil {
					return nil, fmt.Errorf("gemini: tool call %q args: %w", tc.Name, err)
				}
				part := &genai.Part{FunctionCall: &genai.FunctionCall{ID: tc.ID, Name: tc.Name, Args: args}}
				if i < len(sigs) && sigs[i] != "" {
					if raw, err := base64.StdEncoding.DecodeString(sigs[i]); err == nil {
						part.ThoughtSignature = raw
					}
				}
				parts = append(parts, part)
			}
			out = append(out, &genai.Content{Role: "model", Parts: parts})
		case llm.RoleToolResult:
			// Gemini requires a function-call turn with N FunctionCall parts to be
			// answered by a SINGLE following user turn carrying all N
			// FunctionResponse parts (it validates the count against "the function
			// call turn"). The harness records each tool result as its own
			// message, so coalesce the whole run of consecutive tool results into
			// one user Content rather than emitting one Content per result.
			var parts []*genai.Part
			for ; i < len(msgs) && msgs[i].Role == llm.RoleToolResult; i++ {
				tr := msgs[i]
				payload := map[string]any{"output": tr.Content}
				if tr.IsError {
					payload = map[string]any{"error": tr.Content}
				}
				parts = append(parts, &genai.Part{FunctionResponse: &genai.FunctionResponse{
					ID:       tr.ToolCallID,
					Name:     names[tr.ToolCallID],
					Response: payload,
					Parts:    functionResponseParts(tr.Attachments),
				}})
			}
			i-- // the for loop's i++ will re-advance past the last result
			out = append(out, &genai.Content{Role: "user", Parts: parts})
		}
	}
	return out, nil
}

// functionResponseParts carries a tool result's images inside its
// FunctionResponse (multimodal function responses). Gemini 3 and later reject an
// image part placed next to the FunctionResponse instead: "Requests ending with a
// model turn are not supported."
func functionResponseParts(atts []llm.Attachment) []*genai.FunctionResponsePart {
	var parts []*genai.FunctionResponsePart
	for _, att := range atts {
		data, err := base64.StdEncoding.DecodeString(att.Base64Data)
		if err != nil {
			continue
		}
		parts = append(parts, &genai.FunctionResponsePart{InlineData: &genai.FunctionResponseBlob{MIMEType: att.MimeType, Data: data}})
	}
	return parts
}

func appendImageParts(parts []*genai.Part, atts []llm.Attachment) []*genai.Part {
	for _, att := range atts {
		data, err := base64.StdEncoding.DecodeString(att.Base64Data)
		if err != nil {
			continue
		}
		parts = append(parts, &genai.Part{InlineData: &genai.Blob{MIMEType: att.MimeType, Data: data}})
	}
	return parts
}

func argsToMap(s string) (map[string]any, error) {
	if strings.TrimSpace(s) == "" {
		return map[string]any{}, nil
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		return nil, err
	}
	return m, nil
}

// decodeSigs reads per-tool-call thought signatures from ProviderExtra,
// tolerating both the in-memory []string and the []any that survives a DB JSON
// round-trip (json normalizes both).
func decodeSigs(extra map[string]any) []string {
	if extra == nil {
		return nil
	}
	v, ok := extra[sigKey]
	if !ok {
		return nil
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	var sigs []string
	if err := json.Unmarshal(raw, &sigs); err != nil {
		return nil
	}
	return sigs
}

// decodeTextSig reads the text part's signature, "" when absent.
func decodeTextSig(extra map[string]any) string {
	s, _ := extra[textSigKey].(string)
	return s
}

func synthID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return "call_" + hex.EncodeToString(b[:])
}

// --- response accumulation (shared by Call and streaming) ---

type respAcc struct {
	content  strings.Builder
	thoughts strings.Builder
	calls    []llm.ToolCall
	sigs     []string // base64 per call, index-aligned to calls
	textSig  string   // base64 signature carried by the turn's text part
	usage    *genai.GenerateContentResponseUsageMetadata
	finish   genai.FinishReason
	anySig   bool
	// Multi-hop continuation state: usage within a single hop is overwritten as
	// chunks arrive, then folded into the committed accumulators when advancing
	// to the next continuation hop. PromptTokens/CacheReadTokens anchor on hop 1
	// so context-window compaction sees the true prompt size, while output and
	// thinking counts sum across all hops.
	hasCommittedUsage    bool
	firstPrompt          int
	firstCacheRead       int
	sumCandTokens        int
	sumOutTokens         int
	answeredWithoutCount bool
	sawMaxTokens         bool
	hopFinish            genai.FinishReason
	hopCandidateCount    int
	hopHasAnswer         bool
	hopToken             []byte // continuationToken to resume this hop from
	// Refusal evidence (see refusal()): promptFeedback when the PROMPT was
	// blocked, else the candidate's finishMessage and safetyRatings.
	// finishMsg is also the StopMessage of a non-refusal stop.
	promptFeedback *genai.GenerateContentResponsePromptFeedback
	finishMsg      string
	ratings        []*genai.SafetyRating
}

func hopOutputTokens(u *genai.GenerateContentResponseUsageMetadata) (cand, out int) {
	if u == nil {
		return 0, 0
	}
	cand = int(u.CandidatesTokenCount)
	thoughts := int(u.ThoughtsTokenCount)
	out = cand + thoughts
	if thoughts == 0 && int(u.TotalTokenCount) > int(u.PromptTokenCount)+cand {
		out = int(u.TotalTokenCount) - int(u.PromptTokenCount)
	}
	return cand, out
}

// cumulativeOutputCounts returns the running candidate-token count, total
// output+thinking token count, and whether any hop produced answer content
// without reporting a non-zero candidate token count.
func (a *respAcc) cumulativeOutputCounts() (cand, out int, answeredWithoutCount bool) {
	hc, ho := hopOutputTokens(a.usage)
	cand = a.sumCandTokens + hc
	out = a.sumOutTokens + ho
	answeredWithoutCount = a.answeredWithoutCount || (a.hopHasAnswer && hc == 0)
	return cand, out, answeredWithoutCount
}

// beginNextHop folds the finished hop's usage into the multi-hop accumulators
// and resets per-hop tracking before issuing a continuation request.
func (a *respAcc) beginNextHop() {
	if a.usage != nil {
		if !a.hasCommittedUsage {
			a.firstPrompt = int(a.usage.PromptTokenCount)
			a.firstCacheRead = int(a.usage.CachedContentTokenCount)
			a.hasCommittedUsage = true
		}
		hc, ho := hopOutputTokens(a.usage)
		a.sumCandTokens += hc
		a.sumOutTokens += ho
		if a.hopHasAnswer && hc == 0 {
			a.answeredWithoutCount = true
		}
	} else if a.hopHasAnswer {
		a.answeredWithoutCount = true
	}
	a.usage = nil
	a.hopFinish = ""
	a.hopCandidateCount = 0
	a.hopHasAnswer = false
	a.hopToken = nil
}

// promptBlockedStopReason is the StopReason for a turn whose prompt Gemini
// blocked. Gemini returns no candidate at all then — so no finishReason — and
// the turn would otherwise persist with an empty stop reason. The native
// blockReason is kept in Refusal.Category.
const promptBlockedStopReason = "PROMPT_BLOCKED"

// refusalFinishReasons are the finishReasons meaning a policy filter stopped
// the output (safety, blocklist, prohibited content, PII, recitation), as
// opposed to a normal, length or tool-call ending.
var refusalFinishReasons = map[genai.FinishReason]bool{
	genai.FinishReasonSafety:                 true,
	genai.FinishReasonRecitation:             true,
	genai.FinishReasonBlocklist:              true,
	genai.FinishReasonProhibitedContent:      true,
	genai.FinishReasonSPII:                   true,
	genai.FinishReasonImageSafety:            true,
	genai.FinishReasonImageProhibitedContent: true,
	genai.FinishReasonImageRecitation:        true,
}

func (a *respAcc) add(resp *genai.GenerateContentResponse) {
	if resp == nil {
		return
	}
	if resp.UsageMetadata != nil {
		a.usage = resp.UsageMetadata
	}
	// A blocked prompt arrives as promptFeedback with NO candidates (only in the
	// first stream chunk), so capture it before the early return below.
	if pf := resp.PromptFeedback; pf != nil && pf.BlockReason != "" {
		a.promptFeedback = pf
	}
	if len(resp.Candidates) == 0 {
		return
	}
	a.hopCandidateCount = len(resp.Candidates)
	cand := resp.Candidates[0]
	// Streaming chunks may carry intermediate checkpoint tokens (with an empty
	// finishReason). A terminal non-CONTINUATION finishReason without a token
	// discards them, so a finished generation is never resumed from a stale
	// checkpoint.
	if len(cand.ContinuationToken) > 0 {
		a.hopToken = cand.ContinuationToken
	} else if endsGeneration(cand.FinishReason) {
		a.hopToken = nil
	}
	if cand.FinishReason != "" {
		a.finish = cand.FinishReason
		a.hopFinish = cand.FinishReason
		a.finishMsg = cand.FinishMessage
		a.ratings = cand.SafetyRatings
		if cand.FinishReason == genai.FinishReasonMaxTokens {
			a.sawMaxTokens = true
		}
	} else {
		if cand.FinishMessage != "" {
			a.finishMsg = cand.FinishMessage
		}
		if len(cand.SafetyRatings) > 0 {
			a.ratings = cand.SafetyRatings
		}
	}
	if cand.Content == nil {
		return
	}
	for _, part := range cand.Content.Parts {
		switch {
		case part.FunctionCall != nil:
			fc := part.FunctionCall
			id := fc.ID
			if id == "" {
				id = synthID()
			}
			args, _ := json.Marshal(fc.Args)
			a.calls = append(a.calls, llm.ToolCall{ID: id, Name: fc.Name, Arguments: string(args)})
			a.hopHasAnswer = true
			sig := ""
			if len(part.ThoughtSignature) > 0 {
				sig = base64.StdEncoding.EncodeToString(part.ThoughtSignature)
				a.anySig = true
			}
			a.sigs = append(a.sigs, sig)
		case part.Thought:
			a.thoughts.WriteString(part.Text)
		case part.Text != "":
			a.content.WriteString(part.Text)
			a.hopHasAnswer = true
		}
		// Streaming splits the text across chunks and signs only the last one,
		// so keep the most recent signature seen outside a function call.
		if part.FunctionCall == nil && len(part.ThoughtSignature) > 0 {
			a.textSig = base64.StdEncoding.EncodeToString(part.ThoughtSignature)
		}
	}
}

// endsGeneration reports whether a candidate's finishReason ends the
// generation: set, and not the intermediate CONTINUATION.
func endsGeneration(r genai.FinishReason) bool {
	return r != "" && r != genai.FinishReasonUnspecified && r != genai.FinishReasonContinuation
}

func (a *respAcc) response() *llm.Response {
	stopReason := string(a.finish)
	// Do not let an empty trailing STOP hop launder an earlier MAX_TOKENS cap
	// exhaustion into a clean stop when no answer or tool call was produced.
	if a.content.Len() == 0 && len(a.calls) == 0 && a.sawMaxTokens && a.finish == genai.FinishReasonStop {
		stopReason = string(genai.FinishReasonMaxTokens)
	}
	r := &llm.Response{
		Content:    a.content.String(),
		Thoughts:   a.thoughts.String(),
		ToolCalls:  a.calls,
		StopReason: stopReason,
		Refusal:    a.refusal(),
	}
	if r.Refusal == nil {
		r.StopMessage = a.finishMsg // a refusal's message is its Explanation
	}
	if a.promptFeedback != nil && r.StopReason == "" {
		r.StopReason = promptBlockedStopReason
	}
	if a.hasCommittedUsage {
		totalCand, totalOut, _ := a.cumulativeOutputCounts()
		r.Usage = llm.Usage{
			PromptTokens:     a.firstPrompt,
			CompletionTokens: totalCand,
			TotalTokens:      a.firstPrompt + totalOut,
			CacheReadTokens:  a.firstCacheRead,
		}
	} else if a.usage != nil {
		r.Usage = llm.Usage{
			PromptTokens:     int(a.usage.PromptTokenCount),
			CompletionTokens: int(a.usage.CandidatesTokenCount),
			TotalTokens:      int(a.usage.TotalTokenCount),
			CacheReadTokens:  int(a.usage.CachedContentTokenCount),
		}
	}
	if a.anySig || a.textSig != "" {
		r.ProviderExtra = map[string]any{}
		if a.anySig {
			r.ProviderExtra[sigKey] = a.sigs
		}
		if a.textSig != "" {
			r.ProviderExtra[textSigKey] = a.textSig
		}
	}
	return r
}

// refusal reports why Gemini declined, if it did: a blocked prompt
// (promptFeedback.blockReason) takes precedence over a filtered output
// (a policy finishReason). Nil for any other turn.
func (a *respAcc) refusal() *llm.Refusal {
	if pf := a.promptFeedback; pf != nil {
		return &llm.Refusal{
			Category:    string(pf.BlockReason),
			Explanation: firstNonEmpty(pf.BlockReasonMessage, blockedRatings(pf.SafetyRatings)),
		}
	}
	if !refusalFinishReasons[a.finish] {
		return nil
	}
	return &llm.Refusal{
		Category:    string(a.finish),
		Explanation: firstNonEmpty(a.finishMsg, blockedRatings(a.ratings)),
	}
}

// blockedRatings summarizes the safety ratings that actually caused a block
// (e.g. "blocked: HARM_CATEGORY_DANGEROUS_CONTENT (HIGH)"), as a fallback
// explanation when Gemini sent no message. Empty if none is marked blocked.
func blockedRatings(ratings []*genai.SafetyRating) string {
	var parts []string
	for _, sr := range ratings {
		if sr == nil || !sr.Blocked {
			continue
		}
		s := string(sr.Category)
		if sr.Probability != "" {
			s += " (" + string(sr.Probability) + ")"
		}
		parts = append(parts, s)
	}
	if len(parts) == 0 {
		return ""
	}
	return "blocked: " + strings.Join(parts, ", ")
}

func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return ""
}

// --- streaming ---

type geminiStream struct {
	ctx          context.Context
	provider     *provider
	contents     []*genai.Content
	activeCfg    *genai.GenerateContentConfig
	requestedMax int32
	hops         int
	budgetHops   int
	hopRequired  bool
	closed       bool

	next func() (*genai.GenerateContentResponse, error, bool)
	stop func()
	cur  llm.StreamEvent
	acc  respAcc
	err  error
	// first is the chunk already pulled during stream establishment (so an
	// overload before the first token could be retried). The initial Next()
	// consumes it instead of pulling again; hasFirst gates that one-shot.
	first    *genai.GenerateContentResponse
	hasFirst bool
}

func (s *geminiStream) Next() bool {
	if s.closed {
		return false
	}
	for {
		var resp *genai.GenerateContentResponse
		var err error
		var ok bool
		if s.hasFirst {
			resp, ok, s.hasFirst = s.first, true, false
			s.first = nil
		} else {
			resp, err, ok = s.next()
		}
		if err != nil {
			s.closed = true
			if s.hops > 1 && !s.hopRequired && (s.ctx == nil || s.ctx.Err() == nil) {
				// Best-effort MAX_TOKENS continuation failed mid-stream;
				// fall back cleanly to what was already accumulated.
				return false
			}
			s.err = err
			return false
		}
		if !ok {
			if s.advanceHop() {
				continue
			}
			s.closed = true
			return false
		}
		s.cur = llm.StreamEvent{}
		prevCalls := len(s.acc.calls)
		s.acc.add(resp)
		if len(resp.Candidates) == 0 || resp.Candidates[0].Content == nil {
			return true
		}
		var text, thoughts strings.Builder
		for _, part := range resp.Candidates[0].Content.Parts {
			switch {
			case part.FunctionCall != nil:
				// accumulated above; surfaced below as a preview start event
			case part.Thought:
				thoughts.WriteString(part.Text)
			case part.Text != "":
				text.WriteString(part.Text)
			}
		}
		s.cur.DeltaText = text.String()
		s.cur.DeltaThoughts = thoughts.String()
		// Preview the first newly-seen tool call (authoritative calls come from
		// Response()).
		if len(s.acc.calls) > prevCalls {
			tc := s.acc.calls[prevCalls]
			s.cur.ToolCallStart = &llm.ToolCallStart{ID: tc.ID, Name: tc.Name}
			s.cur.ToolCallDelta = &llm.ToolCallDelta{ID: tc.ID, ArgumentsDelta: tc.Arguments}
		}
		return true
	}
}

// advanceHop transparently opens the next stream segment when the completed hop
// ended with CONTINUATION (or MAX_TOKENS with remaining answer budget) and
// returned a continuationToken.
func (s *geminiStream) advanceHop() bool {
	if s.closed || s.provider == nil {
		return false
	}
	action, contErr := nextContinuationAction(&s.acc, s.requestedMax, s.activeCfg.MaxOutputTokens, s.hops, s.budgetHops)
	if contErr != nil {
		s.err = contErr
		return false
	}
	if !action.follow {
		return false
	}
	if s.stop != nil {
		s.stop()
		s.stop = nil
	}
	s.acc.beginNextHop()
	s.hops++
	s.hopRequired = action.required
	if action.incrementedBudget {
		s.budgetHops++
	}
	s.activeCfg = cloneConfigForContinuation(s.activeCfg, action.nextMaxOutput, action.token)

	ps, err := s.provider.openStreamHop(s.ctx, s.contents, s.activeCfg)
	if err != nil {
		if action.required || (s.ctx != nil && s.ctx.Err() != nil) {
			s.err = fmt.Errorf("gemini stream continuation hop %d: %w", s.hops, err)
		}
		return false
	}
	s.next = ps.next
	s.stop = ps.stop
	s.first = ps.first
	s.hasFirst = ps.ok
	return true
}

func (s *geminiStream) Event() llm.StreamEvent  { return s.cur }
func (s *geminiStream) Response() *llm.Response { return s.acc.response() }
func (s *geminiStream) Err() error              { return s.err }
func (s *geminiStream) Close() {
	s.closed = true
	if s.stop != nil {
		s.stop()
		s.stop = nil
	}
}
