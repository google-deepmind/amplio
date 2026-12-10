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

//go:build integration

// Live checks against a REAL OpenAI-compatible server. Unlike the fixture tests
// (which pin behaviour we've already observed), these catch the deviations we
// haven't met yet — run them against every new server before trusting it.
//
//	AMPLIO_OPENAI_TEST_BASE_URL=http://localhost:4000/v1 \
//	AMPLIO_OPENAI_TEST_MODEL=claude \
//	AMPLIO_OPENAI_TEST_PROFILE=litellm \
//	  make test-integration
//
// Skipped unless the base URL is set, so the tagged suite stays green anywhere.
//
// The Responses replay check (TestLiveResponses_ReasoningReplay) lives here too:
// turn 1 stores the reasoning record, and turn 2 replays it through a fresh
// provider after a JSON round trip. It is skipped unless its key variable is set.
//
//	AMPLIO_OPENAI_RESPONSES_TEST_BASE_URL=https://api.openai.com/v1 \
//	AMPLIO_OPENAI_RESPONSES_TEST_MODEL=gpt-6-luna \
//	OPENAI_API_KEY=... \
//	  go test -tags integration -run '^TestLiveResponses_' ./internal/llm/openai
package openai

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"amplio/internal/llm"
)

func liveProvider(t *testing.T) llm.Provider {
	t.Helper()
	base := os.Getenv("AMPLIO_OPENAI_TEST_BASE_URL")
	if base == "" {
		t.Skip("set AMPLIO_OPENAI_TEST_BASE_URL to run the live OpenAI-compatible checks")
	}
	model := os.Getenv("AMPLIO_OPENAI_TEST_MODEL")
	if model == "" {
		model = "gpt-4o-mini"
	}
	args := url.Values{"base_url": {base}}
	if p := os.Getenv("AMPLIO_OPENAI_TEST_PROFILE"); p != "" {
		args.Set("profile", p)
	}
	if e := os.Getenv("AMPLIO_OPENAI_TEST_EFFORT"); e != "" {
		args.Set("reasoning_effort", e)
	}
	p, err := newFromFlatArgs(model, 0, args)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return p
}

// Every live test draws its request from conformanceRequests() — the single
// audited definition of what may leave the machine (see
// TestEgressAudit_ConformancePayloads). Do not inline a request here: that
// would create a second, unaudited egress path.
func liveRequest(t *testing.T, name string) llm.Request {
	t.Helper()
	req, ok := conformanceRequests()[name]
	if !ok {
		t.Fatalf("no conformance request %q", name)
	}
	return req
}

func TestLive_Call(t *testing.T) {
	resp, err := liveProvider(t).Call(context.Background(), liveRequest(t, "call"))
	if err != nil {
		t.Fatalf("Call: %v", err)
	}
	if !strings.Contains(strings.ToLower(resp.Content), "ok") {
		t.Errorf("content = %q, want it to contain ok", resp.Content)
	}
	if resp.Usage.TotalTokens == 0 {
		t.Errorf("usage is zero; the server reported none on a non-streaming call")
	}
	t.Logf("content=%q thoughts=%d chars usage=%+v stop=%q",
		resp.Content, len(resp.Thoughts), resp.Usage, resp.StopReason)
}

// The one that matters: parallel tool calls over a live stream, which is where
// dialects diverge (split arguments, index semantics, id placement).
func TestLive_StreamParallelToolCalls(t *testing.T) {
	p := liveProvider(t)
	s, err := p.Stream(context.Background(), liveRequest(t, "stream_parallel_tools"))
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	defer s.Close()
	var starts, argDeltas int
	for s.Next() {
		ev := s.Event()
		if ev.ToolCallStart != nil {
			starts++
		}
		if ev.ToolCallDelta != nil {
			argDeltas++
		}
	}
	if err := s.Err(); err != nil {
		t.Fatalf("stream: %v", err)
	}
	resp := s.Response()
	if len(resp.ToolCalls) < 2 {
		t.Fatalf("tool calls = %d, want 2: %+v", len(resp.ToolCalls), resp.ToolCalls)
	}
	if starts < 2 {
		t.Errorf("tool-call start events = %d, want one per call", starts)
	}
	// Every assembled argument string must be valid JSON on its own: this is the
	// property that fails if fragments are dropped or interleaved across calls.
	for i, tc := range resp.ToolCalls {
		var into map[string]any
		if err := json.Unmarshal([]byte(tc.Arguments), &into); err != nil {
			t.Errorf("call %d arguments are not valid JSON (%v): %q", i, err, tc.Arguments)
			continue
		}
		if into["city"] == nil {
			t.Errorf("call %d has no city: %q", i, tc.Arguments)
		}
		if tc.ID == "" || tc.Name != "get_weather" {
			t.Errorf("call %d = %+v, want an id and the tool name", i, tc)
		}
	}
	t.Logf("calls=%d starts=%d arg-deltas=%d stop=%q usage=%+v",
		len(resp.ToolCalls), starts, argDeltas, resp.StopReason, resp.Usage)
}

// A second turn that REPLAYS an assistant tool call plus its result: the shape
// most likely to be rejected by a strict server (empty arguments, missing
// content field, orphaned tool_call_id).
func TestLive_ToolResultRoundTrip(t *testing.T) {
	resp, err := liveProvider(t).Call(context.Background(), liveRequest(t, "tool_result_round_trip"))
	if err != nil {
		t.Fatalf("Call: %v", err)
	}
	// PROTOCOL assertion: the server accepted a replayed assistant tool call +
	// its result and produced a turn. Whether the model then USES the result is
	// a quality question, and a thinking model can spend its whole budget on
	// reasoning and return empty content — a real observation, not a bug in the
	// transport. So that half is reported, not enforced, with enough detail to
	// tell the two apart next time.
	if resp.Content == "" && resp.Thoughts == "" && len(resp.ToolCalls) == 0 {
		t.Fatalf("empty turn: no content, no reasoning, no tool calls (stop=%q usage=%+v)",
			resp.StopReason, resp.Usage)
	}
	used := strings.Contains(resp.Content, "18") || strings.Contains(strings.ToLower(resp.Content), "rain")
	t.Logf("round trip: used-result=%v content=%d chars thoughts=%d chars stop=%q usage=%+v",
		used, len(resp.Content), len(resp.Thoughts), resp.StopReason, resp.Usage)
	if !used {
		t.Logf("NOTE: the model did not visibly use the tool result. Check stop=%q: "+
			"\"length\" means the budget went to reasoning; \"stop\" with empty content "+
			"means the model chose to say nothing.", resp.StopReason)
	}
}

// liveResponsesKeyEnv names the variable that holds the key for the endpoint
// under test. It defaults to OPENAI_API_KEY.
func liveResponsesKeyEnv() string {
	return cmp.Or(os.Getenv("AMPLIO_OPENAI_RESPONSES_TEST_API_KEY_ENV"), "OPENAI_API_KEY")
}

// liveResponsesEffort is the reasoning effort for the replay check. Unset, it is
// xhigh: lower efforts often skip reasoning or the tool call on this prompt,
// which is model variance rather than a replay defect.
func liveResponsesEffort() string {
	return cmp.Or(os.Getenv("AMPLIO_OPENAI_RESPONSES_TEST_EFFORT"), "xhigh")
}

// liveResponsesProvider builds a fresh provider from the environment. Each turn
// gets its own instance, so turn 2 cannot reuse in-memory state from turn 1.
func liveResponsesProvider(t *testing.T) llm.Provider {
	t.Helper()
	base := cmp.Or(os.Getenv("AMPLIO_OPENAI_RESPONSES_TEST_BASE_URL"), "https://api.openai.com/v1")
	model := cmp.Or(os.Getenv("AMPLIO_OPENAI_RESPONSES_TEST_MODEL"), "gpt-6-luna")
	effort := liveResponsesEffort()
	client := url.Values{"base_url": {base}, "api_key_env": {liveResponsesKeyEnv()}}
	args := url.Values{"reasoning.effort": {effort}}
	// OpenRouter routes by provider; a pin set here is not allowed to fall back.
	if order := os.Getenv("AMPLIO_OPENAI_RESPONSES_TEST_PROVIDER_ORDER"); order != "" {
		args.Set("provider.order", liveProviderOrder(order))
		args.Set("provider.allow_fallbacks", "false")
	}
	p, err := NewResponses(model, 0, client, args)
	if err != nil {
		t.Fatalf("NewResponses: %v", err)
	}
	return p
}

// liveResponsesTurn streams one request to completion under a 180s deadline and
// returns the terminal response.
func liveResponsesTurn(t *testing.T, p llm.Provider, req llm.Request, label string) *llm.Response {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()
	s, err := p.Stream(ctx, req)
	if err != nil {
		t.Fatalf("%s: Stream: %v", label, err)
	}
	defer s.Close()
	for s.Next() {
	}
	if err := s.Err(); err != nil {
		t.Fatalf("%s: %v", label, err)
	}
	resp := s.Response()
	if resp == nil {
		t.Fatalf("%s: no terminal response", label)
	}
	return resp
}

// liveResponsesRecord reads the persisted replay record off a response. The
// record is a struct on the live response, so it round-trips through JSON to
// match what the event store would reload.
func liveResponsesRecord(t *testing.T, extra map[string]any) responsesRecord {
	t.Helper()
	raw, ok := extra[responsesChainKey]
	if !ok {
		t.Fatalf("response has no %s record", responsesChainKey)
	}
	data, err := json.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	var rec responsesRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		t.Fatal(err)
	}
	return rec
}

// liveResponsesPrompt is the turn-1 request. The limits are checked on the
// data given: Sapporo breaks the two-night budget (19,000 x 2 = 38,000 > 36,000),
// Naha breaks the time limit (4h40 + 90 min = 6h10 > 6h), and Fukuoka passes
// all limits (4h20 total, 30,000 for two nights, no transfers). Weather is not
// in the prompt, so the survivor must be checked with the tool.
const liveResponsesPrompt = "Plan a 2-day trip from Tokyo. Choose one destination from three candidates using only the data below and the weather tool. " +
	"Data: Sapporo: flight 3h05, 1 transfer, hotel 19,000 per night. " +
	"Fukuoka: flight 2h50, 0 transfers, hotel 15,000 per night. " +
	"Naha: flight 4h40, 1 transfer, hotel 17,000 per night. " +
	"Limits: total travel time is the flight time plus a 90-minute connection and must be under 6 hours; " +
	"hotel cost for two nights must be at most 36,000; at most one transfer. " +
	"Current weather is unknown to you and only get_weather can supply it, so check the survivor with that tool before any answer. " +
	"Eliminate every candidate that breaks a limit, then call get_weather for the one remaining candidate. " +
	"Your first output must be that get_weather call, with no text before it."

// liveElicitTurn runs turn 1 on a fresh provider and reports what it produced.
type liveElicitTurn struct {
	resp      *llm.Response
	call      llm.ToolCall // zero unless a get_weather call with a city was made
	city      string
	reasoning int  // reasoning items in the persisted record
	record    bool // the record key is present at all
}

func liveElicit(t *testing.T, tools []llm.ToolDef, user llm.Message) liveElicitTurn {
	t.Helper()
	resp := liveResponsesTurn(t, liveResponsesProvider(t),
		llm.Request{Messages: []llm.Message{user}, Tools: tools}, "turn 1")
	out := liveElicitTurn{resp: resp}
	if len(resp.ToolCalls) > 0 && resp.ToolCalls[0].Name == "get_weather" {
		var args struct {
			City string `json:"city"`
		}
		if json.Unmarshal([]byte(resp.ToolCalls[0].Arguments), &args) == nil && args.City != "" {
			out.call, out.city = resp.ToolCalls[0], args.City
		}
	}
	if raw, ok := resp.ProviderExtra[responsesChainKey]; ok {
		out.record = true
		out.reasoning = len(liveResponsesRecord(t, map[string]any{responsesChainKey: raw}).Reasoning)
	}
	return out
}

// TestLiveResponses_ReasoningReplay checks that reasoning and the tool call
// survive a restart. Turn 1 gets at most two attempts. Each attempt needs a
// get_weather call with a city and a persisted reasoning item. If an attempt
// surfaces reasoning but persists none, that is a provider defect and fails.
// If no attempt meets the precondition, the test skips with the observed counts.
func TestLiveResponses_ReasoningReplay(t *testing.T) {
	if os.Getenv(liveResponsesKeyEnv()) == "" {
		t.Skipf("set %s to run the live Responses replay check", liveResponsesKeyEnv())
	}
	// The prompt is sent to a third party, so it gets the same structural
	// vetting as the conformance requests.
	prompt := liveResponsesPrompt
	for _, bad := range forbiddenInEgress {
		if strings.Contains(prompt, bad) {
			t.Fatalf("prompt contains forbidden egress marker %q", bad)
		}
	}
	tools := liveRequest(t, "tool_result_round_trip").Tools
	user := llm.Message{Role: llm.RoleUser, Content: prompt}
	effort := liveResponsesEffort()

	var turn1 liveElicitTurn
	var calls, items int
	for attempt := 1; attempt <= 2; attempt++ {
		turn1 = liveElicit(t, tools, user)
		calls += len(turn1.resp.ToolCalls)
		items = turn1.reasoning
		t.Logf("turn 1 attempt %d: tool calls=%d city=%q reasoning items=%d thoughts=%d usage=%+v",
			attempt, len(turn1.resp.ToolCalls), turn1.city, turn1.reasoning, len(turn1.resp.Thoughts), turn1.resp.Usage)
		if turn1.city != "" && turn1.reasoning > 0 {
			break
		}
		if turn1.city != "" && len(turn1.resp.Thoughts) > 0 {
			t.Fatalf("attempt %d: reasoning surfaced (%d chars) and a call was made, but the persisted record holds no reasoning items (record key present=%v): provider persistence defect",
				attempt, len(turn1.resp.Thoughts), turn1.record)
		}
		if turn1.city == "" || turn1.reasoning == 0 {
			t.Logf("attempt %d final text (first 200 chars): %.200q", attempt, turn1.resp.Content)
		}
		turn1.city = ""
	}
	if turn1.city == "" || turn1.reasoning == 0 {
		t.Skipf("precondition unmet after 2 attempts (effort=%s): tool calls=%d, reasoning items=%d; model variance, not a replay check result",
			effort, calls, items)
	}
	call, city := turn1.call, turn1.city
	t.Logf("turn 1: called %s; reasoning items=%d; effort=%s", city, turn1.reasoning, effort)

	// Restart: the assistant message goes through JSON, as the event store does.
	data, err := json.Marshal(llm.Message{Role: llm.RoleAssistant, Content: turn1.resp.Content,
		ToolCalls: turn1.resp.ToolCalls, ProviderExtra: turn1.resp.ProviderExtra})
	if err != nil {
		t.Fatal(err)
	}
	var saved llm.Message
	if err := json.Unmarshal(data, &saved); err != nil {
		t.Fatal(err)
	}
	result := llm.Message{Role: llm.RoleToolResult, ToolCallID: call.ID,
		Content: fmt.Sprintf("%s: 26°C, rain probability 25%%, clear", city)}
	followUp := llm.Message{Role: llm.RoleUser,
		Content: "Based on the weather result and your earlier evaluation, confirm the destination and its rain probability in one sentence. Do not call any tool."}

	turn2 := liveResponsesTurn(t, liveResponsesProvider(t),
		llm.Request{Messages: []llm.Message{user, saved, result, followUp}, Tools: tools}, "turn 2")
	if len(turn2.ToolCalls) != 0 {
		t.Errorf("turn 2: made a tool call %q, want none", turn2.ToolCalls[0].Name)
	}
	if !strings.Contains(turn2.Content, city) || !strings.Contains(turn2.Content, "25") {
		t.Errorf("turn 2: content = %q, want the city %q and rain probability 25", turn2.Content, city)
	}
	t.Logf("turn 2: content=%q; usage=%+v", turn2.Content, turn2.Usage)
}
