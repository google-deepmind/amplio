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

package openai

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/HugoSmits86/nativewebp"

	"amplio/internal/llm"
)

// serveSSE stands up a fake endpoint replaying a canned SSE body, and captures
// the request it received so tests can assert on what we SEND as well as how we
// parse. This is the whole test strategy: the corpus under testdata/ holds real
// captures from real servers, so "compatible" is evidence rather than belief.
func serveSSE(t *testing.T, body string) (*httptest.Server, *map[string]any) {
	t.Helper()
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.Header().Set("content-type", "text/event-stream")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv, &got
}

func serveJSON(t *testing.T, status int, body string) (*httptest.Server, *map[string]any) {
	t.Helper()
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv, &got
}

// newProvider builds a provider the way createProvider does: one flat arg set,
// divided by llm.SplitArgs using this provider's declaration. Going through the
// real splitter (rather than hand-sorting the two maps here) means these tests
// also pin which side each arg lands on.
func newProvider(t *testing.T, base string, extra ...string) llm.Provider {
	t.Helper()
	args := url.Values{"base_url": {base}}
	for i := 0; i+1 < len(extra); i += 2 {
		args.Set(extra[i], extra[i+1])
	}
	p, err := newFromFlatArgs("test-model", 4096, args)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return p
}

func drain(t *testing.T, s llm.Stream) *llm.Response {
	t.Helper()
	defer s.Close()
	for s.Next() {
	}
	if err := s.Err(); err != nil {
		t.Fatalf("stream error: %v", err)
	}
	return s.Response()
}

func fixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	return string(b)
}

// --- egress audit ------------------------------------------------------------

// conformanceRequests are the ONLY requests the live suite sends to a
// third-party endpoint. They live here (untagged) rather than in the
// integration file so the audit test below can inspect them without the
// integration tag, and so there is exactly one definition of "what we egress".
//
// Every payload is deliberately synthetic. In particular NONE of them carries
// amplio's own system prompt: on the internal build that text describes the
// host environment and must not leave the machine.
func conformanceRequests() map[string]llm.Request {
	weather := llm.ToolDef{
		Name:        "get_weather",
		Description: "Current weather for a city.",
		Schema:      json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}`),
	}
	return map[string]llm.Request{
		"call": {
			Messages: []llm.Message{{Role: llm.RoleUser, Content: "Reply with the single word: ok"}},
		},
		"stream_parallel_tools": {
			Messages: []llm.Message{{Role: llm.RoleUser,
				Content: "Call get_weather for BOTH Tokyo and Paris. Use the tool twice."}},
			Tools: []llm.ToolDef{weather},
		},
		"tool_result_round_trip": {
			Messages: []llm.Message{
				{Role: llm.RoleUser, Content: "What is the weather in Tokyo?"},
				{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
					{ID: "call_1", Name: "get_weather", Arguments: `{"city":"Tokyo"}`}}},
				{Role: llm.RoleToolResult, ToolCallID: "call_1", Content: "18C and raining"},
			},
			Tools: []llm.ToolDef{weather},
		},
	}
}

// forbiddenInEgress are markers of host/corp context that must never reach a
// third-party endpoint. The list is deliberately structural (paths, hostnames,
// tool names) rather than a semantic scrub — it exists to catch the realistic
// regression: someone wiring the live suite to a real agent prompt or a real
// workspace, both of which carry this vocabulary on the internal build.
var forbiddenInEgress = []string{
	"google3", "blaze", "citc", "/cns/", "borg", "xmanager",
	"corp.google", "googleplex", "googlers.com", "@google.com",
	"go/", "cl/", "//depot", "critique", "sponge",
}

// TestEgressAudit_ConformancePayloads prints, and vets, exactly what the live
// suite would send to a third party. Run it before pointing the suite at a new
// vendor: `go test ./internal/llm/openai/ -run TestEgressAudit -v`.
func TestEgressAudit_ConformancePayloads(t *testing.T) {
	for name, req := range conformanceRequests() {
		srv, got := serveJSON(t, 200, `{"choices":[]}`)
		if _, err := newProvider(t, srv.URL).Call(context.Background(), req); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		blob, err := json.Marshal(*got)
		if err != nil {
			t.Fatal(err)
		}
		body := string(blob)
		t.Logf("egress[%s]: %s", name, body)

		// No system prompt: amplio's own carries host-environment text.
		for _, m := range (*got)["messages"].([]any) {
			if role := m.(map[string]any)["role"]; role == "system" || role == "developer" {
				t.Errorf("%s: a %v message is being sent; the conformance payloads must carry no system prompt", name, role)
			}
		}
		lower := strings.ToLower(body)
		for _, marker := range forbiddenInEgress {
			if strings.Contains(lower, marker) {
				t.Errorf("%s: payload contains host/corp marker %q", name, marker)
			}
		}
	}
}

// --- recorded dialects ------------------------------------------------------

// Real capture: Claude via a LiteLLM proxy. The OpenAI-classic dialect — id and
// name only in the first delta per index, arguments split at arbitrary byte
// boundaries (here mid-string: `{"city": "P` + `aris"}`), empty-string argument
// deltas interleaved, finish_reason alone in its own frame, usage in a trailing
// frame whose delta is empty.
func TestStream_LiteLLMClaude_SplitToolArguments(t *testing.T) {
	srv, _ := serveSSE(t, fixture(t, "litellm-claude-tools.sse"))
	resp := drain(t, mustStream(t, newProvider(t, srv.URL)))

	if len(resp.ToolCalls) != 2 {
		t.Fatalf("tool calls = %d, want 2: %+v", len(resp.ToolCalls), resp.ToolCalls)
	}
	want := []string{`{"city": "Tokyo"}`, `{"city": "Paris"}`}
	for i, tc := range resp.ToolCalls {
		if tc.Name != "get_weather" {
			t.Errorf("call %d name = %q, want get_weather", i, tc.Name)
		}
		if tc.Arguments != want[i] {
			t.Errorf("call %d args = %q, want %q", i, tc.Arguments, want[i])
		}
		if !strings.HasPrefix(tc.ID, "toolu_") {
			t.Errorf("call %d id = %q, want the server's id carried through", i, tc.ID)
		}
	}
	if resp.StopReason != "tool_calls" {
		t.Errorf("stop reason = %q, want tool_calls", resp.StopReason)
	}
	if resp.Content == "" {
		t.Errorf("content is empty; the capture has text before the calls")
	}
	if resp.Usage.TotalTokens != 498 {
		t.Errorf("usage total = %d, want 498 (from the trailing usage-only frame)", resp.Usage.TotalTokens)
	}
}

// Real capture: Gemini via the same proxy — the "whole call in one delta"
// dialect, with non-standard ids and no argument splitting. Same accumulator,
// no special-casing.
func TestStream_LiteLLMGemini_WholeToolCallPerDelta(t *testing.T) {
	srv, _ := serveSSE(t, fixture(t, "litellm-gemini-tools.sse"))
	resp := drain(t, mustStream(t, newProvider(t, srv.URL)))

	if len(resp.ToolCalls) != 2 {
		t.Fatalf("tool calls = %d, want 2: %+v", len(resp.ToolCalls), resp.ToolCalls)
	}
	got := []string{resp.ToolCalls[0].Arguments, resp.ToolCalls[1].Arguments}
	want := []string{`{"city": "Tokyo"}`, `{"city": "Paris"}`}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("call %d args = %q, want %q", i, got[i], want[i])
		}
	}
	if resp.StopReason != "tool_calls" {
		t.Errorf("stop reason = %q, want tool_calls", resp.StopReason)
	}
	if resp.Usage.TotalTokens != 170 {
		t.Errorf("usage total = %d, want 170", resp.Usage.TotalTokens)
	}
}

// LiteLLM/Gemini attaches opaque thought signatures to tool calls. Amplio must
// preserve those fields across its event DB and replay them on the assistant
// tool-call message; otherwise later tool turns can lose Gemini's reasoning
// context even though the visible call id/name/arguments survived.
func TestStream_LiteLLMGemini_ReplaysToolProviderFields(t *testing.T) {
	srv, _ := serveSSE(t, fixture(t, "litellm-gemini-tools.sse"))
	resp := drain(t, mustStream(t, newProvider(t, srv.URL, "capture_extras", "true")))
	if resp.ProviderExtra == nil {
		t.Fatal("ProviderExtra = nil, want captured LiteLLM/Gemini tool metadata")
	}
	if _, ok := resp.ProviderExtra[toolCallExtraFieldsKey]; !ok {
		t.Fatalf("ProviderExtra lacks %q: %+v", toolCallExtraFieldsKey, resp.ProviderExtra)
	}
	if _, ok := resp.ProviderExtra[providerSpecificFieldsKey]; !ok {
		t.Fatalf("existing message-level provider metadata was lost: %+v", resp.ProviderExtra)
	}

	// Simulate persistence: AssistantEvent.ProviderExtra is JSON-encoded by the DB
	// and decoded later as generic map[string]any before convertMessages sees it.
	blob, err := json.Marshal(resp.ProviderExtra)
	if err != nil {
		t.Fatal(err)
	}
	var revived map[string]any
	if err := json.Unmarshal(blob, &revived); err != nil {
		t.Fatal(err)
	}

	msgs := convertMessages(llm.Request{Messages: []llm.Message{{
		Role: llm.RoleAssistant, Content: resp.Content, ToolCalls: resp.ToolCalls, ProviderExtra: revived,
	}}})
	assistant := msgs[0].(map[string]any)
	calls := assistant["tool_calls"].([]any)
	if len(calls) != 2 {
		t.Fatalf("replayed tool calls = %d, want 2", len(calls))
	}
	first := calls[0].(map[string]any)
	fields, ok := first["provider_specific_fields"].(map[string]json.RawMessage)
	if !ok {
		t.Fatalf("first tool call provider_specific_fields = %#v", first["provider_specific_fields"])
	}
	var sig string
	if err := json.Unmarshal(fields["thought_signature"], &sig); err != nil || sig == "" {
		t.Errorf("first tool call thought_signature missing after DB round trip: %#v", fields)
	}
	// Gemini parallel calls sign the first call only in this real capture. Do not
	// invent an empty provider_specific_fields object for the second call.
	second := calls[1].(map[string]any)
	if _, ok := second["provider_specific_fields"]; ok {
		t.Errorf("second tool call unexpectedly grew provider_specific_fields: %#v", second)
	}
}

func TestStream_LiteLLMGemini_CaptureExtrasOffByDefault(t *testing.T) {
	srv, _ := serveSSE(t, fixture(t, "litellm-gemini-tools.sse"))
	resp := drain(t, mustStream(t, newProvider(t, srv.URL)))
	if resp.ProviderExtra != nil {
		t.Fatalf("ProviderExtra = %+v with capture_extras unset, want nil", resp.ProviderExtra)
	}
}

// Google's official Gemini OpenAI-compatible endpoint places required thought
// signatures under tool_calls[].extra_content.google.thought_signature. This is
// a different wire shape from LiteLLM's provider_specific_fields and must be
// round-tripped unchanged for the next tool-result turn.
func TestCall_GeminiExtraContentSurvivesDBReplay(t *testing.T) {
	srv, _ := serveJSON(t, 200, `{"choices":[{"finish_reason":"tool_calls","message":{"content":"","tool_calls":[{"id":"function-call-1","type":"function","function":{"name":"get_github_repo","arguments":"{\"owner\":\"google-deepmind\",\"repo\":\"amplio\"}"},"extra_content":{"google":{"thought_signature":"gemini-sig-1"}}}]}}]}`)
	resp, err := newProvider(t, srv.URL, "capture_extras", "true").Call(context.Background(), llm.Request{})
	if err != nil {
		t.Fatalf("Call: %v", err)
	}
	if resp.ProviderExtra == nil {
		t.Fatal("ProviderExtra = nil, want Gemini tool-call extra_content")
	}

	blob, err := json.Marshal(resp.ProviderExtra)
	if err != nil {
		t.Fatal(err)
	}
	var revived map[string]any
	if err := json.Unmarshal(blob, &revived); err != nil {
		t.Fatal(err)
	}
	msgs := convertMessages(llm.Request{Messages: []llm.Message{{
		Role: llm.RoleAssistant, ToolCalls: resp.ToolCalls, ProviderExtra: revived,
	}}})
	call := msgs[0].(map[string]any)["tool_calls"].([]any)[0].(map[string]any)
	extraContent, ok := call["extra_content"].(map[string]json.RawMessage)
	if !ok {
		t.Fatalf("replayed extra_content = %#v", call["extra_content"])
	}
	var googleFields map[string]string
	if err := json.Unmarshal(extraContent["google"], &googleFields); err != nil {
		t.Fatal(err)
	}
	if got := googleFields["thought_signature"]; got != "gemini-sig-1" {
		t.Errorf("thought_signature = %q, want gemini-sig-1", got)
	}
}

func TestStream_GeminiExtraContentSurvivesDBReplay(t *testing.T) {
	const body = `data: {"choices":[{"index":0,"delta":{"role":"assistant","content":"","tool_calls":[{"id":"function-call-1","type":"function","function":{"name":"get_github_repo","arguments":"{\"owner\":\"google-deepmind\",\"repo\":\"amplio\"}"},"extra_content":{"google":{"thought_signature":"gemini-stream-sig"}}}]},"finish_reason":"tool_calls"}]}

data: [DONE]
`
	srv, _ := serveSSE(t, body)
	resp := drain(t, mustStream(t, newProvider(t, srv.URL, "capture_extras", "true")))
	fields := replayToolCallExtraFields(resp.ProviderExtra)
	if len(fields) != 1 {
		t.Fatalf("tool extra fields = %#v, want one entry", fields)
	}
	var googleFields map[string]string
	if err := json.Unmarshal(fields[0].ExtraContent["google"], &googleFields); err != nil {
		t.Fatal(err)
	}
	if got := googleFields["thought_signature"]; got != "gemini-stream-sig" {
		t.Errorf("thought_signature = %q, want gemini-stream-sig", got)
	}
}

func TestConvertMessages_MalformedToolExtraFieldsAreIgnored(t *testing.T) {
	msgs := convertMessages(llm.Request{Messages: []llm.Message{{
		Role:          llm.RoleAssistant,
		ToolCalls:     []llm.ToolCall{{ID: "c1", Name: "f", Arguments: `{}`}},
		ProviderExtra: map[string]any{toolCallExtraFieldsKey: "not-json"},
	}}})
	call := msgs[0].(map[string]any)["tool_calls"].([]any)[0].(map[string]any)
	if _, ok := call["provider_specific_fields"]; ok {
		t.Errorf("malformed captured metadata should be ignored, got %#v", call)
	}
	if _, ok := call["extra_content"]; ok {
		t.Errorf("malformed captured metadata should not produce extra_content, got %#v", call)
	}
}

// Real capture from the REFERENCE implementation (api.openai.com, gpt-5.4-nano).
// This is the dialect every other server claims compatibility with, and it is
// the most aggressive splitter of the three: arguments arrive in four fragments
// per call, broken MID-KEY (`{"ci` + `ty": ` + `"Tokyo` + `"}`), each call opens
// with an empty-string argument delta, finish_reason arrives alone, and usage
// rides a trailing frame whose `choices` array is EMPTY. Any per-frame JSON
// parsing dies here.
func TestStream_OpenAIReference_MidKeyArgumentSplits(t *testing.T) {
	srv, _ := serveSSE(t, fixture(t, "openai-nano-tools.sse"))
	resp := drain(t, mustStream(t, newProvider(t, srv.URL, "profile", "openai")))

	if len(resp.ToolCalls) != 2 {
		t.Fatalf("tool calls = %d, want 2: %+v", len(resp.ToolCalls), resp.ToolCalls)
	}
	want := []string{`{"city": "Tokyo"}`, `{"city": "Paris"}`}
	for i, tc := range resp.ToolCalls {
		if tc.Arguments != want[i] {
			t.Errorf("call %d args = %q, want %q", i, tc.Arguments, want[i])
		}
		if tc.Name != "get_weather" || !strings.HasPrefix(tc.ID, "call_") {
			t.Errorf("call %d = %+v, want the server's id and name carried through", i, tc)
		}
	}
	if resp.StopReason != "tool_calls" {
		t.Errorf("stop reason = %q, want tool_calls", resp.StopReason)
	}
	// Usage arrives in the choices-less trailing frame.
	if resp.Usage.TotalTokens != 182 {
		t.Errorf("usage total = %d, want 182", resp.Usage.TotalTokens)
	}
}

// Real capture from a local ollama server (qwen3.5). A third shape again: the
// whole tool call arrives in ONE delta, `role: "assistant"` repeats on EVERY
// frame rather than just the first, reasoning comes back under `reasoning`
// (not `reasoning_content`), and no usage appears at all unless the request
// asked for it — which is why profile=ollama sends stream_options.
func TestStream_Ollama_WholeCallsAndRepeatedRole(t *testing.T) {
	srv, _ := serveSSE(t, fixture(t, "ollama-qwen35-tools.sse"))
	resp := drain(t, mustStream(t, newProvider(t, srv.URL, "profile", "ollama")))

	if len(resp.ToolCalls) != 2 {
		t.Fatalf("tool calls = %d, want 2: %+v", len(resp.ToolCalls), resp.ToolCalls)
	}
	want := []string{`{"city":"Tokyo"}`, `{"city":"Paris"}`}
	for i, tc := range resp.ToolCalls {
		if tc.Arguments != want[i] {
			t.Errorf("call %d args = %q, want %q", i, tc.Arguments, want[i])
		}
		if tc.Name != "get_weather" || tc.ID == "" {
			t.Errorf("call %d = %+v, want the server id and name", i, tc)
		}
	}
	if resp.StopReason != "tool_calls" {
		t.Errorf("stop reason = %q, want tool_calls", resp.StopReason)
	}
	// The reasoning stream is the bulk of this capture; it must land in
	// Thoughts rather than being mistaken for content.
	if len(resp.Thoughts) == 0 {
		t.Error("no thoughts captured; the `reasoning` deltas were dropped")
	}
	if resp.Content != "" {
		t.Errorf("content = %q, want empty (this turn is reasoning + tool calls)", resp.Content)
	}
}

// --- hand-built edge cases --------------------------------------------------

func TestStream_Tolerances(t *testing.T) {
	tests := []struct {
		name  string
		sse   string
		check func(*testing.T, *llm.Response)
	}{{
		// Keep-alive comments, an unknown SSE field, a blank-line separator and a
		// CRLF line ending all appear in the wild; none is data.
		name: "noise lines are skipped",
		// ": OPENROUTER PROCESSING" is a real keep-alive some gateways emit to
		// hold the connection open; a parser that feeds comment lines to JSON
		// dies on it.
		sse: ": ping\n: OPENROUTER PROCESSING\n\nevent: message\r\n" +
			`data: {"choices":[{"delta":{"content":"hi"}}]}` + "\n\n" +
			": keep-alive\ndata: [DONE]\n",
		check: func(t *testing.T, r *llm.Response) {
			if r.Content != "hi" {
				t.Errorf("content = %q, want hi", r.Content)
			}
		},
	}, {
		// One event may span several data: lines; they are joined with a newline
		// and decoded once, at the blank line that ends the event.
		name: "payload split across data lines is one event",
		sse: "data: {\"choices\":[{\"delta\":\n" +
			`data: {"content":"hi"}}]}` + "\n\n" +
			"data: [DONE]\n",
		check: func(t *testing.T, r *llm.Response) {
			if r.Content != "hi" {
				t.Errorf("content = %q, want hi", r.Content)
			}
		},
	}, {
		// A malformed line with no blank line after it costs only its own event.
		name: "malformed line does not swallow the next event",
		sse:  "data: {bad\n" + `data: {"choices":[{"delta":{"content":"ok"}}]}` + "\n\n",
		check: func(t *testing.T, r *llm.Response) {
			if r.Content != "ok" {
				t.Errorf("content = %q, want ok", r.Content)
			}
		},
	}, {
		// A truncated final event is dropped, not decoded in part.
		name: "truncated final event at EOF is dropped",
		sse: `data: {"choices":[{"delta":{"content":"hi"}}]}` + "\n\n" +
			`data: {"choices":[{"delta":{"content":" lo`,
		check: func(t *testing.T, r *llm.Response) {
			if r.Content != "hi" {
				t.Errorf("content = %q, want hi", r.Content)
			}
		},
	}, {
		// No [DONE] sentinel: EOF ends the stream, and what we accumulated stands.
		name: "missing DONE sentinel",
		sse:  `data: {"choices":[{"delta":{"content":"done-less"},"finish_reason":"stop"}]}` + "\n",
		check: func(t *testing.T, r *llm.Response) {
			if r.Content != "done-less" || r.StopReason != "stop" {
				t.Errorf("got %q/%q, want done-less/stop", r.Content, r.StopReason)
			}
		},
	}, {
		// A tool call with neither id nor index: index defaults to 0 and the id is
		// synthesized, because the event loop matches results to calls by id.
		name: "tool call without id or index",
		sse: `data: {"choices":[{"delta":{"tool_calls":[{"function":{"name":"f","arguments":"{}"}}]}}]}` + "\n" +
			"data: [DONE]\n",
		check: func(t *testing.T, r *llm.Response) {
			if len(r.ToolCalls) != 1 {
				t.Fatalf("tool calls = %d, want 1", len(r.ToolCalls))
			}
			if r.ToolCalls[0].ID != "call_0" || r.ToolCalls[0].Name != "f" {
				t.Errorf("got %+v, want synthesized id call_0 and name f", r.ToolCalls[0])
			}
		},
	}, {
		// Interleaved parallel calls: frames for index 1 arrive between frames for
		// index 0, so arrival order must not drive assembly.
		name: "interleaved parallel calls",
		sse: `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"a","function":{"name":"f","arguments":"{\"x\":"}}]}}]}` + "\n" +
			`data: {"choices":[{"delta":{"tool_calls":[{"index":1,"id":"b","function":{"name":"g","arguments":"{\"y\":"}}]}}]}` + "\n" +
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"1}"}}]}}]}` + "\n" +
			`data: {"choices":[{"delta":{"tool_calls":[{"index":1,"function":{"arguments":"2}"}}]}}]}` + "\n" +
			"data: [DONE]\n",
		check: func(t *testing.T, r *llm.Response) {
			if len(r.ToolCalls) != 2 {
				t.Fatalf("tool calls = %d, want 2", len(r.ToolCalls))
			}
			if r.ToolCalls[0].ID != "a" || r.ToolCalls[0].Arguments != `{"x":1}` {
				t.Errorf("call 0 = %+v, want a/{\"x\":1}", r.ToolCalls[0])
			}
			if r.ToolCalls[1].ID != "b" || r.ToolCalls[1].Arguments != `{"y":2}` {
				t.Errorf("call 1 = %+v, want b/{\"y\":2}", r.ToolCalls[1])
			}
		},
	}, {
		// Some OpenAI-compatible layers reuse index 0 for every parallel call
		// while still sending distinct stable IDs. Keying only by index merges the
		// calls and concatenates two complete JSON objects into invalid arguments.
		name: "duplicate indexes with distinct ids",
		sse: `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_ag3uhay4","function":{"name":"read_file","arguments":"{\"path\":\"a.rs\"}"}}]}}]}` + "\n" +
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_mqsdew2c","function":{"name":"read_file","arguments":"{\"path\":\"b.rs\"}"}}]}}]}` + "\n" +
			"data: [DONE]\n",
		check: func(t *testing.T, r *llm.Response) {
			if len(r.ToolCalls) != 2 {
				t.Fatalf("tool calls = %d, want 2: %+v", len(r.ToolCalls), r.ToolCalls)
			}
			want := []struct {
				id   string
				args string
			}{
				{"call_ag3uhay4", `{"path":"a.rs"}`},
				{"call_mqsdew2c", `{"path":"b.rs"}`},
			}
			for i, tc := range r.ToolCalls {
				if tc.ID != want[i].id || tc.Name != "read_file" || tc.Arguments != want[i].args {
					t.Errorf("call %d = %+v, want id=%q/name=read_file/args=%q", i, tc, want[i].id, want[i].args)
				}
			}
		},
	}, {
		// Captured from LiteLLM 1.81.9's Responses->Chat bridge:
		// reused index 0 with ID-less arguments contiguous to each call ID.
		name: "duplicate index idless continuation follows current call",
		sse:  fixture(t, "litellm-1.81.9-responses-duplicate-index-idless.sse"),
		check: func(t *testing.T, r *llm.Response) {
			if len(r.ToolCalls) != 2 {
				t.Fatalf("tool calls = %d, want 2: %+v", len(r.ToolCalls), r.ToolCalls)
			}
			want := []struct {
				id   string
				args string
			}{
				{"call_GfRGryhRhzGG8I3di4cjFJVc", `{"city":"New York","note":"New York is recorded."}`},
				{"call_EUC80q683nSYojK0s65kcN4b", `{"city":"London","note":"London is recorded."}`},
			}
			for i, w := range want {
				if got := r.ToolCalls[i]; got.ID != w.id || got.Name != "record_city" || got.Arguments != w.args {
					t.Errorf("call %d = %+v, want id=%q/name=record_city/args=%q", i, got, w.id, w.args)
				}
			}
		},
	}, {
		// A real ID may arrive after an initial fragment that had only an index.
		// That is still one call, not a duplicate-index collision.
		name: "late id stays on the existing call",
		sse: `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"f","arguments":"{\"x\":"}}]}}]}` + "\n" +
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"real-id","function":{"arguments":"1}"}}]}}]}` + "\n" +
			"data: [DONE]\n",
		check: func(t *testing.T, r *llm.Response) {
			if len(r.ToolCalls) != 1 {
				t.Fatalf("tool calls = %d, want 1: %+v", len(r.ToolCalls), r.ToolCalls)
			}
			if got := r.ToolCalls[0]; got.ID != "real-id" || got.Name != "f" || got.Arguments != `{"x":1}` {
				t.Errorf("call = %+v, want real-id/f/{\"x\":1}", got)
			}
		},
	}, {
		// Reasoning under either field name lands in Thoughts.
		name: "reasoning_content and reasoning",
		sse: `data: {"choices":[{"delta":{"reasoning_content":"think "}}]}` + "\n" +
			`data: {"choices":[{"delta":{"reasoning":"more"}}]}` + "\n" +
			`data: {"choices":[{"delta":{"content":"answer"}}]}` + "\n" +
			"data: [DONE]\n",
		check: func(t *testing.T, r *llm.Response) {
			if r.Thoughts != "think more" {
				t.Errorf("thoughts = %q, want %q", r.Thoughts, "think more")
			}
			if r.Content != "answer" {
				t.Errorf("content = %q, want answer", r.Content)
			}
		},
	}, {
		// A frame with no choices at all (the usage-only tail) and one with a
		// null delta must not panic or lose the usage.
		name: "choiceless and null-delta frames",
		sse: `data: {"choices":[]}` + "\n" +
			`data: {"choices":[{"delta":null}]}` + "\n" +
			`data: {"choices":[],"usage":{"prompt_tokens":3,"completion_tokens":4,"total_tokens":7}}` + "\n" +
			"data: [DONE]\n",
		check: func(t *testing.T, r *llm.Response) {
			if r.Usage.TotalTokens != 7 {
				t.Errorf("usage total = %d, want 7", r.Usage.TotalTokens)
			}
		},
	}, {
		// A malformed frame is skipped rather than killing a long turn.
		name: "malformed frame is skipped",
		sse: `data: {"choices":[{"delta":{"content":"a"}}]}` + "\n" +
			"data: {not json\n" +
			`data: {"choices":[{"delta":{"content":"b"}}]}` + "\n" +
			"data: [DONE]\n",
		check: func(t *testing.T, r *llm.Response) {
			if r.Content != "ab" {
				t.Errorf("content = %q, want ab", r.Content)
			}
		},
	}, {
		// Reported in the wild: a server that finishes a tool-calling turn with
		// finish_reason "stop" instead of "tool_calls". Nothing may depend on the
		// label — the loop decides a turn had tools by the CALLS being present,
		// so this must still surface as a tool call.
		name: "tool calls with a stop finish_reason",
		sse: `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"t1","function":{"name":"f","arguments":"{}"}}]},"finish_reason":"stop"}]}` + "\n" +
			"data: [DONE]\n",
		check: func(t *testing.T, r *llm.Response) {
			if len(r.ToolCalls) != 1 || r.ToolCalls[0].Name != "f" {
				t.Fatalf("tool calls = %+v, want one despite the stop label", r.ToolCalls)
			}
			if r.StopReason != "stop" {
				t.Errorf("stop reason = %q, want the server's label preserved verbatim", r.StopReason)
			}
		},
	}, {
		// Content as an array of typed parts (some servers do this even in deltas).
		name: "array-of-parts content",
		sse: `data: {"choices":[{"delta":{"content":[{"type":"text","text":"pa"},{"type":"text","text":"rts"}]}}]}` + "\n" +
			"data: [DONE]\n",
		check: func(t *testing.T, r *llm.Response) {
			if r.Content != "parts" {
				t.Errorf("content = %q, want parts", r.Content)
			}
		},
	}}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, _ := serveSSE(t, tt.sse)
			tt.check(t, drain(t, mustStream(t, newProvider(t, srv.URL))))
		})
	}
}

func mustStream(t *testing.T, p llm.Provider) llm.Stream {
	t.Helper()
	s, err := p.Stream(context.Background(), llm.Request{
		Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	return s
}

// --- non-streaming ----------------------------------------------------------

// The empty-choices case is real: a thinking model that spends its whole budget
// on reasoning returns zero choices, and indexing [0] would panic.
func TestCall_EmptyChoices(t *testing.T) {
	srv, _ := serveJSON(t, 200, `{"choices":[],"usage":{"prompt_tokens":7,"completion_tokens":12,"total_tokens":19,
		"completion_tokens_details":{"reasoning_tokens":12,"text_tokens":0}}}`)
	resp, err := newProvider(t, srv.URL).Call(context.Background(), llm.Request{})
	if err != nil {
		t.Fatalf("Call: %v", err)
	}
	if resp.Content != "" || len(resp.ToolCalls) != 0 {
		t.Errorf("want an empty response, got %+v", resp)
	}
	if resp.Usage.TotalTokens != 19 {
		t.Errorf("usage total = %d, want 19 (usage survives an empty turn)", resp.Usage.TotalTokens)
	}
}

func TestCall_ToolCallsAndCachedTokens(t *testing.T) {
	srv, _ := serveJSON(t, 200, `{"choices":[{"finish_reason":"tool_calls","message":{
		"content":"sure","reasoning_content":"pondering",
		"tool_calls":[{"id":"c1","function":{"name":"f","arguments":"{\"a\":1}"}}]}}],
		"usage":{"prompt_tokens":10,"total_tokens":12,"prompt_tokens_details":{"cached_tokens":6}}}`)
	resp, err := newProvider(t, srv.URL).Call(context.Background(), llm.Request{})
	if err != nil {
		t.Fatalf("Call: %v", err)
	}
	if resp.Content != "sure" || resp.Thoughts != "pondering" || resp.StopReason != "tool_calls" {
		t.Errorf("got %+v", resp)
	}
	if len(resp.ToolCalls) != 1 || resp.ToolCalls[0].Arguments != `{"a":1}` {
		t.Errorf("tool calls = %+v", resp.ToolCalls)
	}
	if resp.Usage.CacheReadTokens != 6 {
		t.Errorf("cache read = %d, want 6", resp.Usage.CacheReadTokens)
	}
}

func TestCall_CapturesToolProviderFields(t *testing.T) {
	srv, _ := serveJSON(t, 200, `{"choices":[{"message":{"content":"","provider_specific_fields":{"trace_id":"trace-1"},"tool_calls":[{"id":"c1","function":{"name":"f","arguments":"{}"},"provider_specific_fields":{"thought_signature":"sig-1"}}]}}]}`)
	resp, err := newProvider(t, srv.URL, "capture_extras", "true").Call(context.Background(), llm.Request{})
	if err != nil {
		t.Fatalf("Call: %v", err)
	}
	if _, ok := resp.ProviderExtra[providerSpecificFieldsKey]; !ok {
		t.Fatalf("message-level provider metadata was lost: %+v", resp.ProviderExtra)
	}
	fields := replayToolCallExtraFields(resp.ProviderExtra)
	if len(fields) != 1 {
		t.Fatalf("captured tool extra fields = %#v, want one entry", fields)
	}
	var sig string
	if err := json.Unmarshal(fields[0].ProviderSpecificFields["thought_signature"], &sig); err != nil || sig != "sig-1" {
		t.Errorf("captured provider_specific_fields = %#v, want thought_signature=sig-1", fields[0].ProviderSpecificFields)
	}
}

func TestCall_ErrorEnvelopes(t *testing.T) {
	t.Run("standard envelope", func(t *testing.T) {
		srv, _ := serveJSON(t, 400, `{"error":{"message":"model not found","type":"invalid_request_error"}}`)
		_, err := newProvider(t, srv.URL).Call(context.Background(), llm.Request{})
		if err == nil || !strings.Contains(err.Error(), "model not found") {
			t.Fatalf("err = %v, want the server's message", err)
		}
	})
	t.Run("non-standard body", func(t *testing.T) {
		srv, _ := serveJSON(t, 400, `not json at all`)
		_, err := newProvider(t, srv.URL).Call(context.Background(), llm.Request{})
		if err == nil || !strings.Contains(err.Error(), "not json at all") {
			t.Fatalf("err = %v, want the body snippet", err)
		}
	})
}

// --- what we SEND -----------------------------------------------------------

// The conservative-by-default rule: against an unknown server we send nothing
// optional, because several reject unknown request fields outright.
func TestBuildBody_ProfileDefaults(t *testing.T) {
	tests := []struct {
		name           string
		args           []string
		wantMaxField   string
		wantStreamOpts bool
	}{
		{"unknown server defaults to generic", nil, "max_tokens", false},
		{"litellm", []string{"profile", "litellm"}, "max_tokens", true},
		// Measured: ollama accepts and honours stream_options, so we must ask.
		{"ollama", []string{"profile", "ollama"}, "max_tokens", true},
		{"openai", []string{"profile", "openai"}, "max_completion_tokens", true},
		{"explicit override beats the profile", []string{"profile", "ollama", "max_tokens_field", "max_completion_tokens", "stream_usage", "true"}, "max_completion_tokens", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, got := serveSSE(t, "data: [DONE]\n")
			drain(t, mustStream(t, newProvider(t, srv.URL, tt.args...)))
			if _, ok := (*got)[tt.wantMaxField]; !ok {
				t.Errorf("body lacks %s; got keys %v", tt.wantMaxField, keysOf(*got))
			}
			if _, ok := (*got)["stream_options"]; ok != tt.wantStreamOpts {
				t.Errorf("stream_options present = %v, want %v", ok, tt.wantStreamOpts)
			}
		})
	}
}

// tinyWebP is a 1×1 lossless WebP, base64-encoded.
func tinyWebP(t *testing.T) string {
	t.Helper()
	var buf bytes.Buffer
	if err := nativewebp.Encode(&buf, image.NewNRGBA(image.Rect(0, 0, 1, 1)), nil); err != nil {
		t.Fatalf("encode webp: %v", err)
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

// Images are stored as WebP when that is smaller, so a server not known to
// take WebP gets them as PNG.
func TestBuildBody_WebPOnlyWhereTheServerTakesIt(t *testing.T) {
	webp := tinyWebP(t)
	tests := []struct {
		name     string
		args     []string
		wantMime string
	}{
		{"unknown server defaults to generic", nil, "image/png"},
		{"openai", []string{"profile", "openai"}, "image/webp"},
		{"vllm", []string{"profile", "vllm"}, "image/webp"},
		{"litellm", []string{"profile", "litellm"}, "image/png"},
		{"ollama", []string{"profile", "ollama"}, "image/png"},
		{"webp=true beats the profile", []string{"webp", "true"}, "image/webp"},
		{"webp=false beats the profile", []string{"profile", "openai", "webp", "false"}, "image/png"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, got := serveSSE(t, "data: [DONE]\n")
			s, err := newProvider(t, srv.URL, tt.args...).Stream(context.Background(), llm.Request{
				Messages: []llm.Message{{Role: llm.RoleUser, Content: "look",
					Attachments: []llm.Attachment{{MimeType: "image/webp", Base64Data: webp}}}},
			})
			if err != nil {
				t.Fatalf("Stream: %v", err)
			}
			drain(t, s)
			msgs := (*got)["messages"].([]any)
			parts := msgs[0].(map[string]any)["content"].([]any)
			dataURL := parts[1].(map[string]any)["image_url"].(map[string]any)["url"].(string)
			if want := "data:" + tt.wantMime + ";base64,"; !strings.HasPrefix(dataURL, want) {
				t.Errorf("image url starts %.40q, want %q", dataURL, want)
			}
		})
	}
}

func TestBuildBody_DisableToolCallsSetsToolChoiceNone(t *testing.T) {
	srv, got := serveSSE(t, "data: [DONE]\n")
	s, err := newProvider(t, srv.URL).Stream(context.Background(), llm.Request{
		Messages:         []llm.Message{{Role: llm.RoleUser, Content: "hi"}},
		Tools:            []llm.ToolDef{{Name: "a", Description: "tool a", Schema: []byte(`{"type":"object"}`)}},
		DisableToolCalls: true,
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	drain(t, s)

	if (*got)["tool_choice"] != "none" {
		t.Errorf("tool_choice = %v, want \"none\"", (*got)["tool_choice"])
	}
	if _, ok := (*got)["tools"]; !ok {
		t.Error("tools must stay declared when tool calls are disabled")
	}
}

// Spec args are passed through verbatim so a server-specific knob never needs a
// code change here; dotted keys nest, and values take their natural JSON type.
func TestBuildBody_SpecArgPassthrough(t *testing.T) {
	srv, got := serveJSON(t, 200, `{"choices":[]}`)
	p := newProvider(t, srv.URL,
		"reasoning.effort", "high",
		"provider.order", "cerebras",
		"temperature", "0.25",
		"logprobs", "true",
		"max_tokens", "128", // overrides the provider default
	)
	if _, err := p.Call(context.Background(), llm.Request{}); err != nil {
		t.Fatalf("Call: %v", err)
	}
	body := *got
	reasoning, ok := body["reasoning"].(map[string]any)
	if !ok || reasoning["effort"] != "high" {
		t.Errorf("reasoning = %#v, want nested {effort: high}", body["reasoning"])
	}
	if prov, ok := body["provider"].(map[string]any); !ok || prov["order"] != "cerebras" {
		t.Errorf("provider = %#v, want nested {order: cerebras}", body["provider"])
	}
	if body["temperature"] != 0.25 {
		t.Errorf("temperature = %#v, want float 0.25", body["temperature"])
	}
	if body["logprobs"] != true {
		t.Errorf("logprobs = %#v, want bool true", body["logprobs"])
	}
	// max_tokens is a CLIENT arg: it sets our cap, which buildBody then writes
	// into whichever field the profile selects — rather than being passed through
	// as a second, possibly conflicting, body field.
	if body["max_tokens"] != float64(128) {
		t.Errorf("max_tokens = %#v, want the client arg (128) to set the cap", body["max_tokens"])
	}
	if _, both := body["max_completion_tokens"]; both {
		t.Error("body carries both max_tokens and max_completion_tokens")
	}
	// Client-only args configure us and must never reach the server.
	for _, k := range []string{"base_url", "profile", "api_key_env", "stream_usage", "max_tokens_field", "capture_extras"} {
		if _, leaked := body[k]; leaked {
			t.Errorf("client-only arg %q leaked into the request body", k)
		}
	}
}

// A tool result carrying images has nowhere to put them (a `tool` message must
// be a plain string), so the images ride in a following user turn.
func TestConvertMessages_ToolResultImages(t *testing.T) {
	msgs := convertMessages(llm.Request{
		SystemPrompt: "sys",
		Messages: []llm.Message{
			{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "c1", Name: "view", Arguments: ""}}},
			{Role: llm.RoleToolResult, ToolCallID: "c1", Content: "here",
				Attachments: []llm.Attachment{{MimeType: "image/png", Base64Data: "AAAA"}}},
		},
	})
	if len(msgs) != 4 {
		t.Fatalf("messages = %d, want 4 (system, assistant, tool, image-carrier)", len(msgs))
	}
	assistant := msgs[1].(map[string]any)
	calls := assistant["tool_calls"].([]any)
	fn := calls[0].(map[string]any)["function"].(map[string]any)
	if fn["arguments"] != "{}" {
		t.Errorf("empty arguments = %q, want {} (strict servers reject an empty string)", fn["arguments"])
	}
	tool := msgs[2].(map[string]any)
	if tool["role"] != "tool" || tool["tool_call_id"] != "c1" || tool["content"] != "here" {
		t.Errorf("tool message = %#v", tool)
	}
	carrier := msgs[3].(map[string]any)
	parts, ok := carrier["content"].([]any)
	if carrier["role"] != "user" || !ok || len(parts) != 1 {
		t.Fatalf("image carrier = %#v, want a user turn with one image part", carrier)
	}
	img := parts[0].(map[string]any)["image_url"].(map[string]any)
	if img["url"] != "data:image/png;base64,AAAA" {
		t.Errorf("image url = %v", img["url"])
	}
}

// newFromFlatArgs mirrors createProvider's split for tests that express a spec
// as a single query.
func newFromFlatArgs(model string, maxTokens int, args url.Values) (llm.Provider, error) {
	// Sort the flat set the way a spec's block/query split would, so these tests
	// exercise the same classification production uses.
	block, query := url.Values{}, url.Values{}
	for k, v := range args {
		if ClientArgs[k] || k == "max_tokens" {
			block[k] = v
		} else {
			query[k] = v
		}
	}
	clientArgs, err := llm.ClientArgs(block, ClientArgs)
	if err != nil {
		return nil, err
	}
	modelArgs := query
	maxTokens, err = llm.MaxTokensArg(clientArgs, maxTokens)
	if err != nil {
		return nil, err
	}
	return New(model, maxTokens, clientArgs, modelArgs)
}

func TestNew_Validation(t *testing.T) {
	if _, err := newFromFlatArgs("m", 10, url.Values{"profile": {"nope"}}); err == nil {
		t.Error("unknown profile should fail fast at construction")
	}
	if _, err := newFromFlatArgs("m", 10, url.Values{"max_tokens_field": {"tokens"}}); err == nil {
		t.Error("bogus max_tokens_field should fail fast")
	}
	if _, err := newFromFlatArgs("m", 10, url.Values{"stream_usage": {"yes-please"}}); err == nil {
		t.Error("non-boolean stream_usage should fail fast")
	}
	if _, err := newFromFlatArgs("m", 10, url.Values{"webp": {"sometimes"}}); err == nil {
		t.Error("non-boolean webp should fail fast")
	}
	// An undeclared key in the BLOCK is an error — the half we own is knowable,
	// so a typo is caught here instead of being shipped to the server.
	if _, err := llm.ClientArgs(url.Values{"bse_url": {"http://x"}}, ClientArgs); err == nil {
		t.Error("unknown client arg should fail fast")
	}
	// A model id containing a colon (ollama's "qwen3:30b-a3b") is normal: the
	// spec splits on the FIRST colon only, so it arrives here intact.
	p, err := newFromFlatArgs("qwen3:30b-a3b", 10, url.Values{"base_url": {"http://x/v1"}})
	if err != nil {
		t.Fatalf("New with a colon in the model: %v", err)
	}
	if p.ModelID() != "qwen3:30b-a3b" {
		t.Errorf("ModelID = %q, want the colon preserved", p.ModelID())
	}
}

func keysOf(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// A server that ignores stream:true and answers with plain JSON would otherwise
// look like an empty stream.
func TestStream_NonSSEResponseIsAnError(t *testing.T) {
	srv, _ := serveJSON(t, 200, `{"choices":[{"message":{"content":"not a stream"}}]}`)
	_, err := newProvider(t, srv.URL).Stream(context.Background(), llm.Request{})
	if err == nil || !strings.Contains(err.Error(), "not an SSE stream") {
		t.Fatalf("err = %v, want a clear non-SSE error", err)
	}
}

func TestCall_CapturesMessageExtraContent(t *testing.T) {
	srv, _ := serveJSON(t, 200, `{"choices":[{"message":{"content":"ok","provider_specific_fields":{"trace_id":"trace-1"},"extra_content":{"provider":{"opaque":"message-extra"}}}}]}`)
	resp, err := newProvider(t, srv.URL, "capture_extras", "true").Call(context.Background(), llm.Request{})
	if err != nil {
		t.Fatalf("Call: %v", err)
	}
	if resp.ProviderExtra == nil {
		t.Fatal("ProviderExtra = nil, want captured message-level metadata")
	}
	if _, ok := resp.ProviderExtra[providerSpecificFieldsKey]; !ok {
		t.Fatalf("message-level provider_specific_fields missing: %+v", resp.ProviderExtra)
	}
	raw, ok := resp.ProviderExtra[messageExtraContentKey].(string)
	if !ok || raw == "" {
		t.Fatalf("message-level extra_content missing: %+v", resp.ProviderExtra)
	}
	var got map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatal(err)
	}
	var provider map[string]string
	if err := json.Unmarshal(got["provider"], &provider); err != nil {
		t.Fatal(err)
	}
	if provider["opaque"] != "message-extra" {
		t.Fatalf("message extra_content = %#v, want opaque=message-extra", provider)
	}
}

func TestStream_CapturesMessageExtraContent(t *testing.T) {
	const body = `data: {"choices":[{"index":0,"delta":{"role":"assistant","content":"","provider_specific_fields":{"trace_id":"trace-stream"},"extra_content":{"provider":{"opaque":"stream-extra"}}}}]}

data: [DONE]

`
	srv, _ := serveSSE(t, body)
	resp := drain(t, mustStream(t, newProvider(t, srv.URL, "capture_extras", "true")))

	if resp.ProviderExtra == nil {
		t.Fatal("ProviderExtra = nil, want captured message-level metadata")
	}
	if _, ok := resp.ProviderExtra[providerSpecificFieldsKey]; !ok {
		t.Fatalf("stream message-level provider_specific_fields missing: %+v", resp.ProviderExtra)
	}
	raw, ok := resp.ProviderExtra[messageExtraContentKey].(string)
	if !ok || raw == "" {
		t.Fatalf("stream message-level extra_content missing: %+v", resp.ProviderExtra)
	}
	var got map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatal(err)
	}
	var provider map[string]string
	if err := json.Unmarshal(got["provider"], &provider); err != nil {
		t.Fatal(err)
	}
	if provider["opaque"] != "stream-extra" {
		t.Fatalf("stream message extra_content = %#v, want opaque=stream-extra", provider)
	}
}

// Query args nest by dotted path. A JSON array or object value passes through
// as structured JSON, so OpenRouter's provider.order reaches the wire as an
// array. A key that is both a value and a parent is rejected in either order.
func TestExpandArgs_StructuredValuesAndConflicts(t *testing.T) {
	got, err := expandArgs(url.Values{
		"provider.order":           {`["Meta"]`},
		"provider.allow_fallbacks": {"false"},
		"reasoning.effort":         {"low"},
	})
	if err != nil {
		t.Fatal(err)
	}
	rsEqual(t, "expanded args", got, map[string]any{
		"provider":  map[string]any{"order": []any{"Meta"}, "allow_fallbacks": false},
		"reasoning": map[string]any{"effort": "low"},
	})
	for _, args := range []url.Values{
		{"reasoning": {"x"}, "reasoning.effort": {"low"}},
		{"reasoning.effort": {"low"}, "reasoning": {"x"}},
	} {
		if _, err := expandArgs(args); err == nil {
			t.Errorf("%v: want a conflict error", args)
		}
	}
}

// retryAfter parses the header in both forms against a fixed clock, and the
// cap and invalid cases return 0 so the caller uses the normal backoff.
func TestRetryAfterParse(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	future := func(d time.Duration) string { return now.Add(d).Format(http.TimeFormat) }
	cases := []struct {
		name, value string
		want        time.Duration
	}{
		{"absent", "", 0},
		{"delta seconds", "1", time.Second},
		{"fractional seconds", "1.5", 1500 * time.Millisecond},
		{"http date in future", future(10 * time.Second), 10 * time.Second},
		{"value above cap", "120", maxRetryAfter},
		{"http date far in future", future(time.Hour), maxRetryAfter},
		{"infinite seconds", "Inf", maxRetryAfter},
		{"invalid text", "soon", 0},
		{"not a number", "NaN", 0},
		{"zero", "0", 0},
		{"negative", "-5", 0},
		{"http date in past", now.Add(-time.Minute).Format(http.TimeFormat), 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := http.Header{}
			if c.value != "" {
				h.Set("Retry-After", c.value)
			}
			if got := retryAfter(h, now); got != c.want {
				t.Errorf("retryAfter(%q) = %v, want %v", c.value, got, c.want)
			}
		})
	}
}

// retryReply scripts one response for retryServer.
func retryReply(code int, retryAfterValue string) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		if retryAfterValue != "" {
			w.Header().Set("Retry-After", retryAfterValue)
		}
		w.WriteHeader(code)
		io.WriteString(w, `{"error":{"message":"scripted"}}`)
	}
}

// retryServer answers requests with the scripted replies in order, repeating
// the last one, and counts attempts.
func retryServer(t *testing.T, replies ...func(http.ResponseWriter)) (string, *atomic.Int32) {
	t.Helper()
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i := min(int(n.Add(1))-1, len(replies)-1)
		replies[i](w)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, &n
}

// Integration through the shared postJSON retry loop, against a real HTTP server.

func TestPostJSONHonorsRetryAfterDeltaSeconds(t *testing.T) {
	// 1s is below the 2s backoff, so the backoff floor governs.
	u, n := retryServer(t, retryReply(429, "1"), retryReply(200, ""))
	start := time.Now()
	resp, err := postJSON(context.Background(), http.DefaultClient, u, "", map[string]any{"model": "m"})
	if err != nil {
		t.Fatalf("postJSON: %v", err)
	}
	resp.Body.Close()
	if got := n.Load(); got != 2 {
		t.Errorf("attempts = %d, want 2", got)
	}
	if elapsed := time.Since(start); elapsed < time.Second {
		t.Errorf("elapsed %v, want >= 1s", elapsed)
	}
}

func TestPostJSONHonorsRetryAfterAboveBackoff(t *testing.T) {
	// 3s is above the 2s backoff, so the server value is what the retry waits for.
	u, n := retryServer(t, retryReply(429, "3"), retryReply(200, ""))
	start := time.Now()
	resp, err := postJSON(context.Background(), http.DefaultClient, u, "", map[string]any{"model": "m"})
	if err != nil {
		t.Fatalf("postJSON: %v", err)
	}
	resp.Body.Close()
	if got := n.Load(); got != 2 {
		t.Errorf("attempts = %d, want 2", got)
	}
	if elapsed := time.Since(start); elapsed < 3*time.Second {
		t.Errorf("elapsed %v, want >= 3s (server value)", elapsed)
	}
}

func TestPostJSONHonorsRetryAfterHTTPDate(t *testing.T) {
	when := time.Now().Add(3 * time.Second).UTC().Format(http.TimeFormat)
	u, n := retryServer(t, retryReply(429, when), retryReply(200, ""))
	start := time.Now()
	resp, err := postJSON(context.Background(), http.DefaultClient, u, "", map[string]any{"model": "m"})
	if err != nil {
		t.Fatalf("postJSON: %v", err)
	}
	resp.Body.Close()
	if got := n.Load(); got != 2 {
		t.Errorf("attempts = %d, want 2", got)
	}
	if elapsed := time.Since(start); elapsed < 2*time.Second || elapsed > 6*time.Second {
		t.Errorf("elapsed %v, want about the HTTP-date delay (>= backoff floor, not stuck)", elapsed)
	}
}

func TestPostJSONInvalidRetryAfterFallsBackToBackoff(t *testing.T) {
	u, n := retryServer(t, retryReply(429, "soon"), retryReply(200, ""))
	start := time.Now()
	resp, err := postJSON(context.Background(), http.DefaultClient, u, "", map[string]any{"model": "m"})
	if err != nil {
		t.Fatalf("postJSON: %v", err)
	}
	resp.Body.Close()
	if got := n.Load(); got != 2 {
		t.Errorf("attempts = %d, want 2", got)
	}
	if elapsed := time.Since(start); elapsed < 2*time.Second || elapsed > 4*time.Second {
		t.Errorf("elapsed %v, want the 2s fixed backoff", elapsed)
	}
}

func TestPostJSONBadRequestWithRetryAfterIsNotRetried(t *testing.T) {
	u, n := retryServer(t, retryReply(400, "1"), retryReply(200, ""))
	start := time.Now()
	resp, err := postJSON(context.Background(), http.DefaultClient, u, "", map[string]any{"model": "m"})
	if err == nil {
		resp.Body.Close()
		t.Fatal("want an error for 400")
	}
	if got := n.Load(); got != 1 {
		t.Errorf("attempts = %d, want 1 (4xx is not retried)", got)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("elapsed %v, want an immediate return", elapsed)
	}
}

// A long Retry-After must not hold the call past its context.
func TestPostJSONRetryAfterWaitIsCancellable(t *testing.T) {
	u, _ := retryServer(t, retryReply(429, "30"))
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := postJSON(ctx, http.DefaultClient, u, "", map[string]any{"model": "m"})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want context deadline exceeded", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("elapsed %v: the wait did not abort on context cancel", elapsed)
	}
}
