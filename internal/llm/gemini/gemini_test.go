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

package gemini

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"amplio/internal/llm"

	"google.golang.org/genai"
)

func TestParseGeminiArgs(t *testing.T) {
	g, err := parseGeminiArgs(url.Values{
		"thinking_level":   {"low"},
		"include_thoughts": {"false"},
		"temperature":      {"0.5"},
	})
	if err != nil {
		t.Fatalf("parseGeminiArgs: %v", err)
	}
	if g.thinkingLevel == nil || *g.thinkingLevel != genai.ThinkingLevelLow {
		t.Errorf("thinkingLevel = %v, want LOW", g.thinkingLevel)
	}
	if g.includeThoughts == nil || *g.includeThoughts != false {
		t.Errorf("includeThoughts = %v, want false", g.includeThoughts)
	}
	if g.temperature == nil || *g.temperature != 0.5 {
		t.Errorf("temperature = %v, want 0.5", g.temperature)
	}

	// The whole vocabulary, spelled as a human would: the level is a word in a
	// config file, so MEDIUM and medium must both work.
	for in, want := range map[string]genai.ThinkingLevel{
		"minimal": genai.ThinkingLevelMinimal,
		"LOW":     genai.ThinkingLevelLow,
		"Medium":  genai.ThinkingLevelMedium,
		"high":    genai.ThinkingLevelHigh,
		"XHigh":   genai.ThinkingLevelXhigh,
	} {
		got, err := parseGeminiArgs(url.Values{"thinking_level": {in}})
		if err != nil || got.thinkingLevel == nil || *got.thinkingLevel != want {
			t.Errorf("thinking_level=%q -> %v (err %v), want %v", in, got.thinkingLevel, err, want)
		}
	}

	if _, err := parseGeminiArgs(url.Values{"foo": {"bar"}}); err == nil {
		t.Error("expected error for unknown gemini arg")
	}
	for _, bad := range []string{"maximum", "extra_high"} {
		if _, err := parseGeminiArgs(url.Values{"thinking_level": {bad}}); err == nil {
			t.Errorf("parseGeminiArgs(thinking_level=%q) err = nil, want error for unsupported level", bad)
		}
	}
	// A retired arg must say what to use instead, not just "unknown key": someone
	// hits this with a config written months ago and needs the migration, not a
	// diagnosis.
	_, err = parseGeminiArgs(url.Values{"thinking_budget": {"4096"}})
	if err == nil {
		t.Fatal("expected error for the removed thinking_budget")
	}
	if !strings.Contains(err.Error(), "thinking_level") {
		t.Errorf("thinking_budget error = %q, want it to name thinking_level", err)
	}
	if g, err := parseGeminiArgs(nil); err != nil || g.thinkingLevel != nil {
		t.Errorf("empty args: %+v err=%v", g, err)
	}
}

func TestRespAccAggregatesParts(t *testing.T) {
	resp := &genai.GenerateContentResponse{
		Candidates: []*genai.Candidate{{
			FinishReason: genai.FinishReasonStop,
			Content: &genai.Content{Parts: []*genai.Part{
				{Text: "thinking hard", Thought: true},
				{Text: "hello "},
				{Text: "world"},
				{
					FunctionCall:     &genai.FunctionCall{Name: "ls", Args: map[string]any{"path": "/"}},
					ThoughtSignature: []byte("sigbytes"),
				},
			}},
		}},
		UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
			PromptTokenCount: 10, CandidatesTokenCount: 5, TotalTokenCount: 15, CachedContentTokenCount: 3,
		},
	}
	var acc respAcc
	acc.add(resp)
	r := acc.response()

	if r.Content != "hello world" {
		t.Errorf("content = %q", r.Content)
	}
	if r.Thoughts != "thinking hard" {
		t.Errorf("thoughts = %q", r.Thoughts)
	}
	if r.StopReason != "STOP" {
		t.Errorf("stop = %q", r.StopReason)
	}
	if len(r.ToolCalls) != 1 || r.ToolCalls[0].Name != "ls" || r.ToolCalls[0].Arguments != `{"path":"/"}` {
		t.Fatalf("tool calls = %+v", r.ToolCalls)
	}
	if !strings.HasPrefix(r.ToolCalls[0].ID, "call_") {
		t.Errorf("expected synthesized id, got %q", r.ToolCalls[0].ID)
	}
	if r.Usage != (llm.Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15, CacheReadTokens: 3}) {
		t.Errorf("usage = %+v", r.Usage)
	}
	sigs := decodeSigs(r.ProviderExtra)
	if len(sigs) != 1 || sigs[0] != base64.StdEncoding.EncodeToString([]byte("sigbytes")) {
		t.Errorf("sigs = %v", sigs)
	}
}

func TestRespAccNoSigOmitsProviderExtra(t *testing.T) {
	resp := &genai.GenerateContentResponse{Candidates: []*genai.Candidate{{
		Content: &genai.Content{Parts: []*genai.Part{
			{FunctionCall: &genai.FunctionCall{ID: "x", Name: "f", Args: map[string]any{}}},
		}},
	}}}
	var acc respAcc
	acc.add(resp)
	r := acc.response()
	if r.ProviderExtra != nil {
		t.Errorf("expected nil ProviderExtra with no signatures, got %v", r.ProviderExtra)
	}
	if r.ToolCalls[0].ID != "x" {
		t.Errorf("model-supplied id should be preserved, got %q", r.ToolCalls[0].ID)
	}
}

func TestConvertMessagesRolesAndSignatures(t *testing.T) {
	sig := base64.StdEncoding.EncodeToString([]byte("sigA"))
	msgs := []llm.Message{
		{Role: llm.RoleSystem, Content: "sys"},
		{Role: llm.RoleUser, Content: "hi"},
		{
			Role:          llm.RoleAssistant,
			Content:       "ok",
			ToolCalls:     []llm.ToolCall{{ID: "c1", Name: "ls", Arguments: `{"path":"/"}`}},
			ProviderExtra: map[string]any{sigKey: []string{sig}},
		},
		{Role: llm.RoleToolResult, ToolCallID: "c1", Content: "file listing"},
	}
	contents, err := convertMessages(msgs)
	if err != nil {
		t.Fatal(err)
	}
	if len(contents) != 4 {
		t.Fatalf("contents len = %d", len(contents))
	}
	wantRoles := []string{"user", "user", "model", "user"}
	for i, want := range wantRoles {
		if contents[i].Role != want {
			t.Errorf("content[%d].Role = %q, want %q", i, contents[i].Role, want)
		}
	}

	// Assistant: text part + function call with the replayed thought signature.
	model := contents[2]
	var fc *genai.Part
	for _, p := range model.Parts {
		if p.FunctionCall != nil {
			fc = p
		}
	}
	if fc == nil {
		t.Fatal("no function call part on assistant turn")
	}
	if fc.FunctionCall.Name != "ls" || fc.FunctionCall.ID != "c1" {
		t.Errorf("function call = %+v", fc.FunctionCall)
	}
	if string(fc.ThoughtSignature) != "sigA" {
		t.Errorf("thought signature = %q, want sigA", fc.ThoughtSignature)
	}

	// Tool result: function response with the NAME looked up from the call.
	fr := contents[3].Parts[0].FunctionResponse
	if fr == nil || fr.Name != "ls" || fr.ID != "c1" {
		t.Fatalf("function response = %+v", fr)
	}
	if fr.Response["output"] != "file listing" {
		t.Errorf("response payload = %v", fr.Response)
	}
}

func TestConvertMessagesCoalescesToolResults(t *testing.T) {
	// An assistant turn with TWO tool calls must be answered by a single user
	// turn carrying both FunctionResponse parts (Gemini validates the response
	// part count against "the function call turn"). The harness records each
	// result as its own message; convertMessages must coalesce the run.
	msgs := []llm.Message{
		{Role: llm.RoleUser, Content: "go"},
		{
			Role: llm.RoleAssistant,
			ToolCalls: []llm.ToolCall{
				{ID: "c1", Name: "bash", Arguments: `{}`},
				{ID: "c2", Name: "await_event", Arguments: `{}`},
			},
		},
		{Role: llm.RoleToolResult, ToolCallID: "c1", Content: "out1"},
		{Role: llm.RoleToolResult, ToolCallID: "c2", Content: "out2", IsError: true},
		// An interleaved user message (e.g. an environment notice) must start a
		// fresh content rather than being folded into the tool-result turn.
		{Role: llm.RoleUser, Content: "notice"},
	}
	contents, err := convertMessages(msgs)
	if err != nil {
		t.Fatal(err)
	}
	// user, model, user(2 responses), user(notice).
	if len(contents) != 4 {
		t.Fatalf("contents len = %d, want 4: %+v", len(contents), contents)
	}
	wantRoles := []string{"user", "model", "user", "user"}
	for i, want := range wantRoles {
		if contents[i].Role != want {
			t.Errorf("content[%d].Role = %q, want %q", i, contents[i].Role, want)
		}
	}

	// The model turn made 2 calls; the following user turn must carry exactly 2
	// FunctionResponse parts (the invariant that the 400 error enforced).
	callParts := 0
	for _, p := range contents[1].Parts {
		if p.FunctionCall != nil {
			callParts++
		}
	}
	respParts := 0
	for _, p := range contents[2].Parts {
		if p.FunctionResponse != nil {
			respParts++
		}
	}
	if callParts != 2 || respParts != 2 {
		t.Fatalf("call parts = %d, response parts = %d, want 2 and 2", callParts, respParts)
	}

	// Names looked up from the calls; second carries the error payload.
	fr0 := contents[2].Parts[0].FunctionResponse
	fr1 := contents[2].Parts[1].FunctionResponse
	if fr0.ID != "c1" || fr0.Name != "bash" || fr0.Response["output"] != "out1" {
		t.Errorf("response[0] = %+v", fr0)
	}
	if fr1.ID != "c2" || fr1.Name != "await_event" || fr1.Response["error"] != "out2" {
		t.Errorf("response[1] = %+v", fr1)
	}

	// The interleaved notice survives as its own user turn.
	if contents[3].Parts[0].Text != "notice" {
		t.Errorf("notice content = %+v", contents[3].Parts)
	}
}

// A tool result's images ride INSIDE its FunctionResponse (functionResponse.parts),
// never as sibling parts of the turn: Gemini 3 and later reject the sibling shape
// with "Requests ending with a model turn are not supported." Images attached to
// a user message stay plain inline parts.
func TestConvertMessages_ToolResultImagesInsideFunctionResponse(t *testing.T) {
	png1, png2 := []byte("\x89PNG one"), []byte("\x89PNG two")
	att := func(b []byte) llm.Attachment {
		return llm.Attachment{MimeType: "image/png", Base64Data: base64.StdEncoding.EncodeToString(b)}
	}
	msgs := []llm.Message{
		{Role: llm.RoleUser, Content: "look", Attachments: []llm.Attachment{att(png1)}},
		{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
			{ID: "c1", Name: "view_file", Arguments: `{}`},
			{ID: "c2", Name: "view_file", Arguments: `{}`},
		}},
		{Role: llm.RoleToolResult, ToolCallID: "c1", Content: "Image: one.png", Attachments: []llm.Attachment{att(png1)}},
		{Role: llm.RoleToolResult, ToolCallID: "c2", Content: "Image: two.png", Attachments: []llm.Attachment{att(png1), att(png2)}},
	}
	contents, err := convertMessages(msgs)
	if err != nil {
		t.Fatal(err)
	}
	if user := contents[0].Parts; len(user) != 2 || user[1].InlineData == nil || string(user[1].InlineData.Data) != string(png1) {
		t.Errorf("user turn parts = %+v, want its text then the image inline", user)
	}
	results := contents[2].Parts
	if len(results) != 2 {
		t.Fatalf("tool-result turn has %d parts, want exactly the 2 FunctionResponses", len(results))
	}
	for i, want := range [][]byte{png1, png2} {
		p := results[i]
		if p.InlineData != nil || p.FunctionResponse == nil {
			t.Fatalf("part %d = %+v, want a FunctionResponse and no sibling image", i, p)
		}
		inner := p.FunctionResponse.Parts
		if len(inner) != i+1 {
			t.Fatalf("response %d carries %d images, want %d", i, len(inner), i+1)
		}
		last := inner[len(inner)-1].InlineData
		if last == nil || last.MIMEType != "image/png" || string(last.Data) != string(want) {
			t.Errorf("response %d last image = %+v, want %q as image/png", i, last, want)
		}
	}
}

// build applies the provider's image limits: past them the oldest images leave
// the request, and each leaves a note in its own function response.
func TestBuild_ReplacesImagesOverTheLimits(t *testing.T) {
	img := llm.Attachment{MimeType: "image/png", Base64Data: base64.StdEncoding.EncodeToString([]byte("123456789"))} // 12 base64 bytes
	msgs := []llm.Message{{Role: llm.RoleUser, Content: "look"}}
	for _, id := range []string{"c1", "c2", "c3"} {
		msgs = append(msgs,
			llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: id, Name: "view_file", Arguments: `{}`}}},
			llm.Message{Role: llm.RoleToolResult, ToolCallID: id, Content: "Image: " + id, Attachments: []llm.Attachment{img}})
	}
	p := &provider{model: "gemini-test", maxTokens: 64, imageLimits: llm.ImageLimits{MaxTotalBytes: 20}}

	contents, _, err := p.build(llm.Request{Messages: msgs})
	if err != nil {
		t.Fatal(err)
	}
	response := func(i int) *genai.FunctionResponse { return contents[2+2*i].Parts[0].FunctionResponse }
	if newest := response(2); len(newest.Parts) != 1 {
		t.Errorf("newest response carries %d images, want 1", len(newest.Parts))
	}
	oldest := response(0)
	if out, _ := oldest.Response["output"].(string); len(oldest.Parts) != 0 || !strings.Contains(out, "image omitted") {
		t.Errorf("oldest response = %d images, output %q; want no image and a note", len(oldest.Parts), out)
	}
}

// A bridge lending this provider serves the limits build fits to, so its caller
// can fit the same way before sending.
func TestImageLimits_AreTheEnforcedOnes(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "test-key")
	api, err := NewAPIKey("gemini-4-neon", 64, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		p    llm.Provider
		want llm.ImageLimits
	}{{api, apiImageLimits}, {&provider{imageLimits: vertexImageLimits}, vertexImageLimits}} {
		if got, err := tc.p.(llm.ImageLimiter).ImageLimits(t.Context()); err != nil || got != tc.want {
			t.Errorf("ImageLimits = %+v, %v; want %+v", got, err, tc.want)
		}
	}
}

func TestConvertToolsUsesJSONSchema(t *testing.T) {
	tools := convertTools([]llm.ToolDef{{
		Name:        "t",
		Description: "d",
		Schema:      json.RawMessage(`{"type":"object","properties":{"x":{"type":"string"}}}`),
	}})
	if len(tools) != 1 || len(tools[0].FunctionDeclarations) != 1 {
		t.Fatalf("tools = %+v", tools)
	}
	fd := tools[0].FunctionDeclarations[0]
	if fd.Name != "t" || fd.Description != "d" {
		t.Errorf("decl = %+v", fd)
	}
	if fd.ParametersJsonSchema == nil {
		t.Error("expected ParametersJsonSchema to be set")
	}
	if fd.Parameters != nil {
		t.Error("should pass raw JSON schema, not the typed Parameters")
	}
}

func TestDecodeSigsTolueratesJSONRoundTrip(t *testing.T) {
	if got := decodeSigs(map[string]any{sigKey: []string{"a", "b"}}); len(got) != 2 || got[0] != "a" {
		t.Errorf("in-memory []string: %v", got)
	}
	// After a DB JSON round-trip the slice decodes as []any.
	if got := decodeSigs(map[string]any{sigKey: []any{"a", "b"}}); len(got) != 2 || got[1] != "b" {
		t.Errorf("json []any: %v", got)
	}
	if decodeSigs(nil) != nil || decodeSigs(map[string]any{}) != nil {
		t.Error("expected nil for missing key")
	}
}

func TestArgsToMap(t *testing.T) {
	if m, err := argsToMap(""); err != nil || len(m) != 0 {
		t.Errorf("empty: %v %v", m, err)
	}
	if m, err := argsToMap(`{"a":1}`); err != nil || m["a"] != float64(1) {
		t.Errorf("valid: %v %v", m, err)
	}
	if _, err := argsToMap(`not json`); err == nil {
		t.Error("expected error for invalid json")
	}
}

// TestBuildMapsSystemPromptToSystemInstruction locks the seam the eventloop
// relies on: req.SystemPrompt (the hoisted leading-system cluster) must land in
// Gemini's native SystemInstruction, NOT be demoted to a user turn. (Messages
// still carry the task + any post-task system events; a mid-conversation system
// message is separately demoted to user — see TestConvertMessagesRolesAndSignatures.)
func TestBuildMapsSystemPromptToSystemInstruction(t *testing.T) {
	p := &provider{maxTokens: 1024}
	_, config, err := p.build(llm.Request{
		SystemPrompt: "you are an agent",
		Messages:     []llm.Message{{Role: llm.RoleUser, Content: "the task"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if config.SystemInstruction == nil || len(config.SystemInstruction.Parts) == 0 {
		t.Fatal("SystemInstruction not set from req.SystemPrompt")
	}
	if got := config.SystemInstruction.Parts[0].Text; got != "you are an agent" {
		t.Errorf("SystemInstruction = %q, want %q", got, "you are an agent")
	}
}

// An empty SystemPrompt leaves SystemInstruction unset (no empty system block).
func TestBuildOmitsEmptySystemInstruction(t *testing.T) {
	p := &provider{maxTokens: 1024}
	_, config, err := p.build(llm.Request{
		Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if config.SystemInstruction != nil {
		t.Errorf("SystemInstruction should be nil for empty SystemPrompt, got %+v", config.SystemInstruction)
	}
}

func TestBuildDisableToolCallsSetsModeNone(t *testing.T) {
	p := &provider{maxTokens: 1024}
	tools := []llm.ToolDef{{Name: "a", Description: "tool a", Schema: []byte(`{"type":"object"}`)}}
	msgs := []llm.Message{{Role: llm.RoleUser, Content: "hi"}}

	_, disabled, err := p.build(llm.Request{Tools: tools, Messages: msgs, DisableToolCalls: true})
	if err != nil {
		t.Fatal(err)
	}
	_, normal, err := p.build(llm.Request{Tools: tools, Messages: msgs})
	if err != nil {
		t.Fatal(err)
	}

	if disabled.ToolConfig == nil || disabled.ToolConfig.FunctionCallingConfig == nil ||
		disabled.ToolConfig.FunctionCallingConfig.Mode != genai.FunctionCallingConfigModeNone || len(disabled.Tools) == 0 {
		t.Errorf("disabled: ToolConfig=%+v tools=%d, want mode NONE with tools still declared", disabled.ToolConfig, len(disabled.Tools))
	}
	if normal.ToolConfig != nil {
		t.Errorf("normal request must not set ToolConfig: %+v", normal.ToolConfig)
	}
}

func TestIsTransient(t *testing.T) {
	if isTransient(nil) {
		t.Error("nil error is never transient")
	}
	// Structured API errors: 429 + 5xx retryable, 4xx (other) not.
	transientCodes := []int{429, 500, 502, 503, 504}
	for _, code := range transientCodes {
		if !isTransient(genai.APIError{Code: code}) {
			t.Errorf("APIError code %d should be transient", code)
		}
	}
	for _, code := range []int{400, 401, 403, 404} {
		if isTransient(genai.APIError{Code: code}) {
			t.Errorf("APIError code %d should NOT be transient", code)
		}
	}
	// A structured 400 must win even if the message contains a transient-looking
	// word (the authoritative code should short-circuit the string fallback).
	if isTransient(genai.APIError{Code: 400, Message: "UNAVAILABLE-sounding but really a bad request"}) {
		t.Error("structured 400 must not be overridden by string match")
	}
	// The real-world PREFILL_QUEUE_OVERLOADED 429 (wrapped) is transient.
	prefill := fmt.Errorf("gemini call: %w", genai.APIError{
		Code:    429,
		Status:  "RESOURCE_EXHAUSTED",
		Message: "Resource exhausted ... PREFILL_QUEUE_OVERLOADED",
	})
	if !isTransient(prefill) {
		t.Error("wrapped 429 RESOURCE_EXHAUSTED should be transient")
	}
	// Bare connection errors (no HTTP status) fall back to string signatures.
	for _, s := range []string{"connection reset by peer", "unexpected EOF", "server is Overloaded"} {
		if !isTransient(errors.New(s)) {
			t.Errorf("connection-style error %q should be transient", s)
		}
	}
	if isTransient(errors.New("invalid argument: bad tool schema")) {
		t.Error("a plain non-transient error should fail fast")
	}
}

func TestRetryDelayBoundedJitter(t *testing.T) {
	orig := baseRetryDelay
	baseRetryDelay = time.Second
	t.Cleanup(func() { baseRetryDelay = orig })

	// attempt N targets base*2^(N-1); jitter keeps the result within [75%, 100%].
	for attempt := 1; attempt <= 4; attempt++ {
		target := time.Second << (attempt - 1)
		lo, hi := target*3/4, target
		for range 200 {
			d := retryDelay(attempt)
			if d < lo || d > hi {
				t.Fatalf("attempt %d: delay %v outside [%v, %v]", attempt, d, lo, hi)
			}
		}
	}
	// Beyond the cap, still bounded by maxRetryDelay.
	for range 200 {
		if d := retryDelay(20); d > maxRetryDelay || d < maxRetryDelay*3/4 {
			t.Fatalf("capped delay %v outside [%v, %v]", d, maxRetryDelay*3/4, maxRetryDelay)
		}
	}
	// A zero base yields zero delay (keeps tests fast).
	baseRetryDelay = 0
	if d := retryDelay(3); d != 0 {
		t.Errorf("zero base should give zero delay, got %v", d)
	}
}

func TestWithRetrySucceedsAfterTransient(t *testing.T) {
	orig := baseRetryDelay
	baseRetryDelay = 0
	t.Cleanup(func() { baseRetryDelay = orig })

	var n int
	out, err := withRetry(context.Background(), func() (string, error) {
		n++
		if n < 3 {
			return "", genai.APIError{Code: 503, Status: "UNAVAILABLE"}
		}
		return "ok", nil
	})
	if err != nil {
		t.Fatalf("expected success after retries, got %v", err)
	}
	if out != "ok" || n != 3 {
		t.Errorf("out=%q attempts=%d, want ok/3", out, n)
	}
}

func TestWithRetryExhausts(t *testing.T) {
	orig := baseRetryDelay
	baseRetryDelay = 0
	t.Cleanup(func() { baseRetryDelay = orig })

	var n int
	_, err := withRetry(context.Background(), func() (string, error) {
		n++
		return "", genai.APIError{Code: 429}
	})
	if err == nil {
		t.Fatal("expected error after exhausting retries")
	}
	if n != maxAttempts {
		t.Errorf("attempts=%d, want %d", n, maxAttempts)
	}
}

func TestWithRetryNoRetryOnRealError(t *testing.T) {
	var n int
	_, err := withRetry(context.Background(), func() (string, error) {
		n++
		return "", genai.APIError{Code: 400, Message: "bad request"}
	})
	if err == nil {
		t.Fatal("expected the real error to propagate")
	}
	if n != 1 {
		t.Errorf("attempts=%d, want 1 (real errors fail fast)", n)
	}
}

func TestWithRetryHonorsContextCancel(t *testing.T) {
	orig := baseRetryDelay
	baseRetryDelay = time.Hour // force the backoff wait so cancel is what unblocks
	t.Cleanup(func() { baseRetryDelay = orig })

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // already cancelled
	var n int
	_, err := withRetry(ctx, func() (string, error) {
		n++
		return "", genai.APIError{Code: 503}
	})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err=%v, want context.Canceled", err)
	}
	if n != 1 {
		t.Errorf("attempts=%d, want 1 (cancel before the second try)", n)
	}
}

// The signature rides the LAST part of a turn: a function call when the model
// calls one, the text otherwise. Measured against Vertex (gemini-3.5-flash):
// a text-only turn returns ~1.5-2KB of signature on its text part, and dropping
// it costs the model its reasoning context on the next turn — silently, since
// unlike function-call signatures the API does not validate it.
func TestRespAcc_TextPartSignature(t *testing.T) {
	var acc respAcc
	acc.add(&genai.GenerateContentResponse{Candidates: []*genai.Candidate{{
		Content: &genai.Content{Parts: []*genai.Part{
			{Text: "reasoning", Thought: true},
			{Text: "the answer", ThoughtSignature: []byte("textsig")},
		}},
	}}})
	r := acc.response()
	want := base64.StdEncoding.EncodeToString([]byte("textsig"))
	if got := r.ProviderExtra[textSigKey]; got != want {
		t.Errorf("text signature = %v, want %v", got, want)
	}
	if _, ok := r.ProviderExtra[sigKey]; ok {
		t.Error("no tool calls, so no per-call signature list belongs in ProviderExtra")
	}
}

// Streaming delivers the text in pieces and signs only the last one.
func TestRespAcc_TextSignatureAcrossStreamChunks(t *testing.T) {
	var acc respAcc
	chunk := func(text string, sig []byte) *genai.GenerateContentResponse {
		return &genai.GenerateContentResponse{Candidates: []*genai.Candidate{{
			Content: &genai.Content{Parts: []*genai.Part{{Text: text, ThoughtSignature: sig}}},
		}}}
	}
	acc.add(chunk("hel", nil))
	acc.add(chunk("lo ", nil))
	acc.add(chunk("world", []byte("late-sig")))
	r := acc.response()
	if r.Content != "hello world" {
		t.Errorf("content = %q", r.Content)
	}
	if got, want := r.ProviderExtra[textSigKey], base64.StdEncoding.EncodeToString([]byte("late-sig")); got != want {
		t.Errorf("text signature = %v, want %v", got, want)
	}
}

// Round trip: what the accumulator emits must come back out of a persisted
// message and land on the text part of the replayed turn.
func TestConvertMessages_ReplaysTextSignature(t *testing.T) {
	extra := map[string]any{textSigKey: base64.StdEncoding.EncodeToString([]byte("sigT"))}
	// Survive the DB: ProviderExtra is persisted as JSON.
	blob, err := json.Marshal(extra)
	if err != nil {
		t.Fatal(err)
	}
	var revived map[string]any
	if err := json.Unmarshal(blob, &revived); err != nil {
		t.Fatal(err)
	}

	contents, err := convertMessages([]llm.Message{
		{Role: llm.RoleUser, Content: "hi"},
		{Role: llm.RoleAssistant, Content: "hello", ProviderExtra: revived},
		{Role: llm.RoleUser, Content: "again"},
	})
	if err != nil {
		t.Fatal(err)
	}
	parts := contents[1].Parts
	if len(parts) != 1 || parts[0].Text != "hello" {
		t.Fatalf("assistant parts = %+v", parts)
	}
	if string(parts[0].ThoughtSignature) != "sigT" {
		t.Errorf("text part signature = %q, want sigT", parts[0].ThoughtSignature)
	}
}

// An assistant turn with no signature must not grow an empty one.
func TestConvertMessages_NoSignatureNoField(t *testing.T) {
	contents, err := convertMessages([]llm.Message{{Role: llm.RoleAssistant, Content: "hello"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(contents[0].Parts[0].ThoughtSignature) != 0 {
		t.Errorf("unexpected signature %q", contents[0].Parts[0].ThoughtSignature)
	}
}

// Parsing the level is only half of it: the value has to reach the request.
// This is the half a typo in build() would silently drop, leaving every call
// on the model's default while the spec claims otherwise.
func TestBuild_ThinkingLevelReachesRequest(t *testing.T) {
	req := llm.Request{Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}}}

	args, err := parseGeminiArgs(url.Values{"thinking_level": {"minimal"}})
	if err != nil {
		t.Fatal(err)
	}
	p := &provider{model: "gemini-3.7-flash", maxTokens: 100, cfg: args}
	_, cfg, err := p.build(req)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if cfg.ThinkingConfig == nil || cfg.ThinkingConfig.ThinkingLevel != genai.ThinkingLevelMinimal {
		t.Errorf("ThinkingLevel = %v, want MINIMAL", cfg.ThinkingConfig)
	}

	// Unset must stay unset rather than defaulting to something of our choosing:
	// each model has its own default (MEDIUM on 3.7 Flash, HIGH on the Pros) and
	// picking one here would override it everywhere.
	bare := &provider{model: "gemini-3.7-flash", maxTokens: 100}
	_, cfg, err = bare.build(req)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if cfg.ThinkingConfig.ThinkingLevel != "" {
		t.Errorf("ThinkingLevel = %q with no spec arg, want empty (model default)", cfg.ThinkingConfig.ThinkingLevel)
	}
	if !cfg.ThinkingConfig.IncludeThoughts {
		t.Error("IncludeThoughts = false by default, want true (thoughts must surface)")
	}
}

// thinking_level=xhigh reaches the wire as "XHIGH" on both Vertex AI and the
// Gemini Developer API.
func TestCall_ThinkingLevelXHighWireJSON(t *testing.T) {
	args, err := parseGeminiArgs(url.Values{"thinking_level": {"xhigh"}})
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		cfg  genai.ClientConfig
	}{
		{"vertex", genai.ClientConfig{Backend: genai.BackendVertexAI, Project: "test-project", Location: "global"}},
		{"gemini_api", genai.ClientConfig{Backend: genai.BackendGeminiAPI, APIKey: "test-key"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var body []byte
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ = io.ReadAll(r.Body)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}`))
			}))
			defer srv.Close()

			cfg := tc.cfg
			cfg.HTTPClient = srv.Client()
			cfg.HTTPOptions = genai.HTTPOptions{BaseURL: srv.URL}
			client, err := genai.NewClient(t.Context(), &cfg)
			if err != nil {
				t.Fatalf("genai.NewClient: %v", err)
			}
			p := &provider{client: client, model: "gemini-test", maxTokens: 64, cfg: args}
			if _, err := p.Call(t.Context(), llm.Request{
				Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}},
			}); err != nil {
				t.Fatalf("Call: %v", err)
			}

			var wire struct {
				GenerationConfig struct {
					ThinkingConfig struct {
						ThinkingLevel string `json:"thinkingLevel"`
					} `json:"thinkingConfig"`
				} `json:"generationConfig"`
			}
			if err := json.Unmarshal(body, &wire); err != nil {
				t.Fatalf("unmarshal wire request %s: %v", body, err)
			}
			if got := wire.GenerationConfig.ThinkingConfig.ThinkingLevel; got != "XHIGH" {
				t.Errorf("wire thinkingLevel = %q, want %q (body: %s)", got, "XHIGH", body)
			}
		})
	}
}

// The Developer API backend takes genai's API version: v1 by default (since
// genai v1.78), v1beta via GOOGLE_GENAI_API_VERSION. Vertex stays on v1beta1
// either way.
func TestClients_APIVersion(t *testing.T) {
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}`))
	}))
	defer srv.Close()
	t.Setenv("GEMINI_API_KEY", "test-key")
	t.Setenv("GOOGLE_GEMINI_BASE_URL", srv.URL)
	call := func(t *testing.T, p llm.Provider) string {
		t.Helper()
		paths = nil
		if _, err := p.Call(t.Context(), llm.Request{Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}}}); err != nil {
			t.Fatalf("Call: %v", err)
		}
		if len(paths) != 1 {
			t.Fatalf("paths = %v, want 1 request", paths)
		}
		return paths[0]
	}

	for _, tc := range []struct{ name, env, want string }{
		{"api_key_default", "", "/v1/models/gemini-4-neon:generateContent"},
		{"api_key_env_v1beta", "v1beta", "/v1beta/models/gemini-4-neon:generateContent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GOOGLE_GENAI_API_VERSION", tc.env)
			p, err := NewAPIKey("gemini-4-neon", 64, nil, nil)
			if err != nil {
				t.Fatalf("NewAPIKey: %v", err)
			}
			if got := call(t, p); got != tc.want {
				t.Errorf("NewAPIKey(%q) with GOOGLE_GENAI_API_VERSION=%q requested %q, want %q", "gemini-4-neon", tc.env, got, tc.want)
			}
		})
	}

	t.Run("vertex_ignores_env", func(t *testing.T) {
		t.Setenv("GOOGLE_GENAI_API_VERSION", "v1beta")
		cfg := vertexClientConfig("test-proj", "global")
		cfg.HTTPClient = srv.Client()
		cfg.HTTPOptions.BaseURL = srv.URL
		client, err := genai.NewClient(t.Context(), cfg)
		if err != nil {
			t.Fatalf("genai.NewClient: %v", err)
		}
		want := "/v1beta1/projects/test-proj/locations/global/publishers/google/models/gemini-test:generateContent"
		if got := call(t, &provider{client: client, model: "gemini-test", maxTokens: 64}); got != want {
			t.Errorf("Vertex client (vertexClientConfig) with GOOGLE_GENAI_API_VERSION=v1beta requested %q, want %q", got, want)
		}
	})
}

// genai follows continuations itself unless told not to; Call and Stream run
// their own loop (hop caps, MAX_TOKENS budget hops, in-place retries, hop-1
// prompt anchoring), so every request must opt out, continuation hops included.
func TestBuild_DisablesAutomaticContinuation(t *testing.T) {
	p := &provider{model: "gemini-test", maxTokens: 100}
	_, cfg, err := p.build(llm.Request{Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}}})
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if cfg.AutomaticContinuation == nil || *cfg.AutomaticContinuation {
		t.Fatalf("AutomaticContinuation = %v, want false", cfg.AutomaticContinuation)
	}
	hop := cloneConfigForContinuation(cfg, 200, []byte("tok"))
	if hop.AutomaticContinuation == nil || *hop.AutomaticContinuation {
		t.Errorf("continuation hop AutomaticContinuation = %v, want false", hop.AutomaticContinuation)
	}
	if string(hop.ContinuationToken) != "tok" || hop.MaxOutputTokens != 200 {
		t.Errorf("hop = token %q max %d, want tok 200", hop.ContinuationToken, hop.MaxOutputTokens)
	}
	if cfg.ContinuationToken != nil {
		t.Errorf("base config gained token %q", cfg.ContinuationToken)
	}
}

// An error event inside the SSE stream surfaces as an error (genai v1.76+): an
// overload before the first chunk is retried like an HTTP 503, and one after
// content fails the stream rather than ending it as if complete.
func TestStream_SSEErrorEvent(t *testing.T) {
	zeroRetryDelay(t)
	errEvent := map[string]any{"error": map[string]any{"code": 503, "message": "overloaded", "status": "UNAVAILABLE"}}
	okChunk := map[string]any{"candidates": []any{map[string]any{
		"content":      map[string]any{"role": "model", "parts": []any{map[string]any{"text": "ok"}}},
		"finishReason": "STOP",
	}}}
	textChunk := map[string]any{"candidates": []any{map[string]any{
		"content": map[string]any{"role": "model", "parts": []any{map[string]any{"text": "par"}}},
	}}}
	req := llm.Request{Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}}}

	t.Run("before_first_chunk_is_retried", func(t *testing.T) {
		calls := 0
		p, closeSrv := newTestServerProvider(t, func(w http.ResponseWriter, r *http.Request) {
			calls++
			if calls == 1 {
				writeSSEChunks(w, errEvent)
				return
			}
			writeSSEChunks(w, okChunk)
		}, 1024)
		defer closeSrv()
		st, err := p.Stream(t.Context(), req)
		if err != nil {
			t.Fatalf("Stream: %v", err)
		}
		defer st.Close()
		for st.Next() {
		}
		if err := st.Err(); err != nil || calls != 2 || st.Response().Content != "ok" {
			t.Errorf("err=%v calls=%d content=%q, want nil 2 ok", err, calls, st.Response().Content)
		}
	})

	t.Run("after_content_fails_the_stream", func(t *testing.T) {
		calls := 0
		p, closeSrv := newTestServerProvider(t, func(w http.ResponseWriter, r *http.Request) {
			calls++
			writeSSEChunks(w, textChunk, errEvent)
		}, 1024)
		defer closeSrv()
		st, err := p.Stream(t.Context(), req)
		if err != nil {
			t.Fatalf("Stream: %v", err)
		}
		defer st.Close()
		for st.Next() {
		}
		var apiErr genai.APIError
		if err := st.Err(); !errors.As(err, &apiErr) || apiErr.Code != 503 || calls != 1 {
			t.Errorf("err=%v calls=%d, want a 503 APIError after 1 call", err, calls)
		}
	})
}
