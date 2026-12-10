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
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"

	"amplio/internal/llm"
)

const (
	rsModel         = "test/model"
	rsHi            = `{"type":"message","role":"user","content":"hi"}`
	rsNext          = `{"type":"message","role":"user","content":"next"}`
	rsMessage       = `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}`
	rsLocalOK       = `{"type":"message","role":"assistant","content":"ok"}`
	rsOK            = `{"id":"r","status":"completed","output":[` + rsMessage + `]}`
	rsPreview       = `{"type":"response.output_text.delta","delta":"preview"}`
	rsAsk           = "What is the weather in Tokyo?"
	rsFixtureUser   = `{"type":"message","role":"user","content":"What is the weather in Tokyo?"}`
	rsFixtureReason = `{"type":"reasoning","id":"rs_fixture","status":"completed","summary":[],"content":[{"type":"reasoning_text","text":"We need call tool."}],"encrypted_content":"fixture-reasoning"}`
	rsFixtureCall   = `{"type":"function_call","call_id":"call_fixture","name":"get_weather","arguments":"{\"city\": \"Tokyo\"}"}`
	rsFixtureResult = `{"type":"function_call_output","call_id":"call_fixture","output":"18C and raining"}`
	rsPostReason    = `{"type":"reasoning","id":"rs_post","summary":[],"encrypted_content":"post-fixture"}`
	rsRefused       = `{"type":"error","code":"invalid_encrypted_content","message":"could not be verified"}`
)

// Script the HTTP peer, not the provider. Each POST consumes one reply, and
// missing or extra POSTs fail the test.
type rsReply struct {
	code  int
	media string
	body  io.Reader
}

type rsPost struct {
	*http.Request
	json map[string]any
}

type rsPeer struct {
	t       *testing.T
	replies []rsReply
	posts   []rsPost
}

func rsBackend(t *testing.T, replies ...rsReply) *rsPeer {
	t.Helper()
	t.Setenv("OPENAI_BASE_URL", "https://gateway.test/env/v1///")
	s := &rsPeer{t: t, replies: replies}
	t.Cleanup(func() {
		if !t.Failed() && len(s.posts) != len(replies) {
			t.Errorf("got %d POSTs, want %d", len(s.posts), len(replies))
		}
	})
	return s
}

func rsDecode(t *testing.T, r io.Reader) any {
	t.Helper()
	d := json.NewDecoder(r)
	d.UseNumber()
	var v any
	if err := d.Decode(&v); err != nil {
		t.Fatal(err)
	}
	if d.Decode(new(any)) != io.EOF {
		t.Fatal("trailing data after JSON value")
	}
	return v
}

func rsEqual(t *testing.T, what string, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		g, _ := json.Marshal(got)
		w, _ := json.Marshal(want)
		t.Fatalf("%s:\n got %s\nwant %s", what, g, w)
	}
}

func (s *rsPeer) RoundTrip(r *http.Request) (*http.Response, error) {
	s.t.Helper()
	if r.Body == nil {
		s.t.Fatal("missing request body")
	}
	defer r.Body.Close()
	n := len(s.posts)
	if n == len(s.replies) {
		s.t.Fatalf("unexpected POST #%d to %s", n+1, r.URL)
	}
	body, ok := rsDecode(s.t, r.Body).(map[string]any)
	if !ok {
		s.t.Fatal("request is not a JSON object")
	}
	rsEqual(s.t, "method", r.Method, http.MethodPost)
	rsEqual(s.t, "Content-Type", r.Header.Get("Content-Type"), "application/json")
	rsEqual(s.t, "Accept", r.Header.Get("Accept"), "text/event-stream")
	s.posts = append(s.posts, rsPost{r, body})
	reply := s.replies[n]
	return &http.Response{
		StatusCode: reply.code, Status: fmt.Sprintf("%d %s", reply.code, http.StatusText(reply.code)),
		Header: http.Header{"Content-Type": {reply.media}}, Body: io.NopCloser(reply.body), Request: r,
	}, nil
}

func (s *rsPeer) provider(limit int, client, query url.Values) llm.Provider {
	s.t.Helper()
	p, err := NewResponses(rsModel, limit, client, query)
	if err != nil {
		s.t.Fatal(err)
	}
	p.(*responsesProvider).http.Transport = s
	return p
}

// history compares the input of POST n (0-based), independently of formatting
// and key order. store and previous_response_id must stay false and absent.
func (s *rsPeer) history(n int, input ...string) {
	s.t.Helper()
	if n >= len(s.posts) {
		s.t.Fatalf("missing POST #%d (got %d)", n+1, len(s.posts))
	}
	b := s.posts[n].json
	rsEqual(s.t, fmt.Sprintf("POST #%d [store, previous_response_id, input]", n+1),
		[]any{b["store"], b["previous_response_id"], b["input"]},
		[]any{false, nil, rsDecode(s.t, strings.NewReader("["+strings.Join(input, ",")+"]"))})
}

func rsJSON(code int, doc string) rsReply {
	return rsReply{code, "application/json", strings.NewReader(doc)}
}

func rsSSE(events ...string) rsReply {
	var b strings.Builder
	for _, e := range events {
		fmt.Fprintf(&b, "data: %s\n\n", e)
	}
	return rsReply{200, "text/event-stream", strings.NewReader(b.String())}
}

// rsFixture is the captured MiniMax turn: reasoning, then a function call.
func rsFixture(t *testing.T) rsReply {
	return rsReply{200, "text/event-stream", strings.NewReader(fixture(t, "minimax-m4-responses-tool.sse"))}
}

// rsDone is a plain completed turn with no reasoning.
func rsDone() rsReply { return rsSSE(rsEnd("completed", rsOK)) }

// rsRefusal refuses retained reasoning before any output.
func rsRefusal() rsReply { return rsSSE(rsRefused) }

// rsResend is the refusal resend: a turn that carries fresh reasoning.
func rsResend() rsReply {
	return rsSSE(rsEnd("completed", rsDoc("completed", rsPostReason, rsMessage)))
}

func rsDoc(status string, items ...string) string {
	return `{"status":"` + status + `","output":[` + strings.Join(items, ",") + `]}`
}

func rsEnd(status, doc string) string {
	return `{"type":"response.` + status + `","response":` + doc + `}`
}

func rsItem(phase string, index int, item string) string {
	return fmt.Sprintf(`{"type":"response.output_item.%s","output_index":%d,"item":%s}`, phase, index, item)
}

// rsMode names the two entry points. Call streams internally and collects the
// terminal response, so every case runs through both.
type rsMode string

const (
	rsCall   rsMode = "Call"
	rsStream rsMode = "Stream"
)

type rsResult struct {
	out    *llm.Response
	err    error
	events []llm.StreamEvent
}

// run calls the provider through the method the mode names. A failure to open
// the exchange is returned as the result's error.
func (m rsMode) run(t *testing.T, p llm.Provider, req llm.Request) rsResult {
	t.Helper()
	var r rsResult
	if m == rsCall {
		r.out, r.err = p.Call(t.Context(), req)
		return r
	}
	s, err := p.Stream(t.Context(), req)
	if err != nil {
		return rsResult{err: err}
	}
	defer s.Close()
	for s.Next() {
		r.events = append(r.events, s.Event())
	}
	r.out, r.err = s.Response(), s.Err()
	if s.Next() {
		t.Fatalf("event escaped after end of stream: %+v", s.Event())
	}
	return r
}

func (r rsResult) ok(t *testing.T) *llm.Response {
	t.Helper()
	if r.err != nil || r.out == nil {
		t.Fatalf("response = %+v, err = %v", r.out, r.err)
	}
	return r.out
}

func (r rsResult) fails(t *testing.T, delivered []llm.StreamEvent, details ...string) {
	t.Helper()
	if r.err == nil {
		t.Fatal("expected failure")
	}
	for _, d := range details {
		if !strings.Contains(r.err.Error(), d) {
			t.Fatalf("error %q does not identify %q", r.err, d)
		}
	}
	if r.out != nil {
		t.Fatalf("failed attempt committed %+v", r.out)
	}
	rsEqual(t, "events before failure", r.events, delivered)
}

func rsUser(text string) llm.Message          { return llm.Message{Role: llm.RoleUser, Content: text} }
func rsHistory(ms ...llm.Message) llm.Request { return llm.Request{Messages: ms} }

func rsToolResult(callID, output string) llm.Message {
	return llm.Message{Role: llm.RoleToolResult, ToolCallID: callID, Content: output}
}

// rsFixtureTool is the tool result that answers the MiniMax call.
func rsFixtureTool() llm.Message { return rsToolResult("call_fixture", "18C and raining") }

// rsSaved returns an assistant message as the event store reloads it: the
// provider extras pass through JSON.
func rsSaved(t *testing.T, r *llm.Response) llm.Message {
	t.Helper()
	m := llm.Message{Role: llm.RoleAssistant, Content: r.Content, ToolCalls: r.ToolCalls}
	if r.ProviderExtra != nil {
		data, err := json.Marshal(r.ProviderExtra)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(data, &m.ProviderExtra); err != nil {
			t.Fatal(err)
		}
	}
	return m
}

// rsRetained streams the MiniMax reasoning turn, then returns the request that
// continues it with the tool result. The replies serve the continuation.
func rsRetained(t *testing.T, client url.Values, replies ...rsReply) (*rsPeer, llm.Provider, llm.Request) {
	t.Helper()
	s := rsBackend(t, append([]rsReply{rsFixture(t)}, replies...)...)
	p := s.provider(128, client, nil)
	out := rsStream.run(t, p, rsHistory(rsUser(rsAsk))).ok(t)
	return s, p, rsHistory(rsUser(rsAsk), rsSaved(t, out), rsFixtureTool())
}

// The captured MiniMax turn streams its reasoning live and returns the call
// from the terminal snapshot. The continuation replays the reasoning item.
func TestResponsesMiniMaxReplay(t *testing.T) {
	s := rsBackend(t, rsFixture(t), rsDone())
	p := s.provider(128, nil, nil)
	first := rsStream.run(t, p, rsHistory(rsUser(rsAsk)))
	out := first.ok(t)
	rsEqual(t, "live deltas", first.events, []llm.StreamEvent{{DeltaThoughts: "We need call"}, {DeltaThoughts: " tool."}})
	rsEqual(t, "terminal calls", out.ToolCalls, []llm.ToolCall{{ID: "call_fixture", Name: "get_weather", Arguments: `{"city": "Tokyo"}`}})

	rsStream.run(t, p, rsHistory(rsUser(rsAsk), rsSaved(t, out), rsFixtureTool())).ok(t)
	s.history(1, rsFixtureUser, rsFixtureReason, rsFixtureCall, rsFixtureResult)
}

// rsOpenAIFixture is the captured gpt-6-luna turn: two reasoning items, then a
// get_weather call for the surviving candidate.
func rsOpenAIFixture(t *testing.T) rsReply {
	return rsReply{200, "text/event-stream", strings.NewReader(fixture(t, "openai-gpt-6-luna-responses-tool.sse"))}
}

const (
	rsOAIAsk     = "Plan a 2-day trip from Tokyo. Evaluate all three candidates against every constraint before acting: (a) total travel time including a 90-minute connection under 6 hours; (b) daytime high between 18°C and 27°C; (c) rain probability below 40%; (d) hotel under ¥18,000/night on a ¥36,000 two-night budget; (e) at most one transfer. Data — Sapporo: total 3h05, high 12°C, rain 20%, hotel ¥12,000, 1 transfer. Fukuoka: total 2h50, high 24°C, rain 55%, hotel ¥15,000, 0 transfers. Naha: total 4h40, high 26°C, rain 25%, hotel ¥17,000, 1 transfer. Eliminate candidates failing any constraint, then call get_weather for exactly one city: the survivor with the lowest rain probability. Your first action must be that tool call; no text reply before it."
	rsOAIUser    = `{"type":"message","role":"user","content":"` + rsOAIAsk + `"}`
	rsOAIReason1 = `{"type":"reasoning","id":"rs_fixture","summary":[],"content":[],"encrypted_content":"fixture-reasoning-5"}`
	rsOAIReason2 = `{"type":"reasoning","id":"rs_fixture_2","summary":[],"content":[],"encrypted_content":"fixture-reasoning-6"}`
	rsOAICall    = `{"type":"function_call","call_id":"call_fixture","name":"get_weather","arguments":"{\"city\":\"Naha\"}"}`
	rsOAIResult  = `{"type":"function_call_output","call_id":"call_fixture","output":"25C and sunny"}`
)

// The captured gpt-6-luna turn streams no text and returns its reasoning and
// the call in the terminal snapshot. The continuation replays both reasoning
// items in order, then the call and its result.
func TestResponsesOpenAIReplay(t *testing.T) {
	s := rsBackend(t, rsOpenAIFixture(t), rsDone())
	p := s.provider(128, nil, nil)
	out := rsStream.run(t, p, rsHistory(rsUser(rsOAIAsk))).ok(t)
	rsEqual(t, "terminal calls", out.ToolCalls, []llm.ToolCall{{ID: "call_fixture", Name: "get_weather", Arguments: `{"city":"Naha"}`}})

	rsStream.run(t, p, rsHistory(rsUser(rsOAIAsk), rsSaved(t, out), rsToolResult("call_fixture", "25C and sunny"))).ok(t)
	s.history(1, rsOAIUser, rsOAIReason1, rsOAIReason2, rsOAICall, rsOAIResult)
}

// Reasoning keeps its order on replay and is inserted before the turn. Text and
// calls are encoded from the plain fields, so their interleaving is not kept.
// Text and thought deltas stream live; calls and reasoning come from the
// terminal snapshot.
func TestResponsesTerminalOrder(t *testing.T) {
	const (
		r1 = `{"type":"reasoning","id":"r1","content":[{"type":"reasoning_text","text":"Plan."}]}`
		m1 = `{"type":"message","id":"m1","role":"assistant","content":[{"type":"output_text","text":"Checking."}]}`
		c1 = `{"type":"function_call","id":"fc1","call_id":"c1","name":"lookup","arguments":"{}","status":"completed"}`
		r2 = `{"type":"reasoning","id":"r2","summary":[{"type":"summary_text","text":"Next."}]}`
		m2 = `{"type":"message","id":"m2","role":"assistant","content":[{"type":"output_text","text":"Done."}]}`
	)
	s := rsBackend(t, rsSSE(
		`{"type":"response.reasoning_text.delta","delta":"Plan."}`,
		`{"type":"response.output_text.delta","delta":"Checking."}`,
		rsItem("added", 2, c1),
		rsEnd("completed", rsDoc("completed", r1, m1, c1, r2, m2)),
	), rsDone())
	p := s.provider(128, nil, nil)
	run := rsStream.run(t, p, rsHistory(rsUser("hi")))
	out := run.ok(t)
	rsEqual(t, "live deltas", run.events, []llm.StreamEvent{{DeltaThoughts: "Plan."}, {DeltaText: "Checking."}})
	rsEqual(t, "content", out.Content, "Checking.Done.")
	rsEqual(t, "thoughts", out.Thoughts, "Plan.\n\nNext.")
	rsEqual(t, "calls", out.ToolCalls, []llm.ToolCall{{ID: "c1", Name: "lookup", Arguments: "{}"}})

	rsStream.run(t, p, rsHistory(rsUser("hi"), rsSaved(t, out), rsToolResult("c1", "42"))).ok(t)
	s.history(1, rsHi, r1, r2,
		`{"type":"message","role":"assistant","content":"Checking.Done."}`,
		`{"type":"function_call","call_id":"c1","name":"lookup","arguments":"{}"}`,
		`{"type":"function_call_output","call_id":"c1","output":"42"}`)
}

// A repeated non-tool ID is not an error. A later reasoning item with a repeated
// ID replays without its ID. Repeated message IDs only concatenate their text.
func TestResponsesDuplicateIDs(t *testing.T) {
	const (
		r  = `{"type":"reasoning","id":"r1","summary":[{"type":"summary_text","text":"s"}]}`
		r2 = `{"type":"reasoning","summary":[{"type":"summary_text","text":"t"}]}`
		a  = `{"type":"message","id":"m1","role":"assistant","content":[{"type":"output_text","text":"a"}]}`
		b  = `{"type":"message","id":"m1","role":"assistant","content":[{"type":"output_text","text":"b"}]}`
	)
	doc := rsDoc("completed", r, a, b, `{"type":"reasoning","id":"r1","summary":[{"type":"summary_text","text":"t"}]}`)
	for _, mode := range []rsMode{rsCall, rsStream} {
		t.Run(string(mode), func(t *testing.T) {
			s := rsBackend(t, rsSSE(rsEnd("completed", doc)), rsDone())
			p := s.provider(128, nil, nil)
			out := mode.run(t, p, rsHistory(rsUser("hi"))).ok(t)
			rsEqual(t, "content", out.Content, "ab")
			mode.run(t, p, rsHistory(rsUser("hi"), rsSaved(t, out), rsUser("next"))).ok(t)
			s.history(1, rsHi, r, r2, `{"type":"message","role":"assistant","content":"ab"}`, rsNext)
		})
	}
}

// Malformed terminal snapshots fail the turn in both modes. A duplicate call
// identity is never guessed, and response.cancelled is not terminal.
func TestResponsesInvalidTerminal(t *testing.T) {
	call := func(id, callID string) string {
		return fmt.Sprintf(`{"type":"function_call","id":%q,"call_id":%q,"name":"lookup","arguments":"{}"}`, id, callID)
	}
	for _, tc := range []struct {
		name, event string
		details     []string
	}{
		{"failed with code", rsEnd("failed", `{"status":"failed","error":{"code":"invalid_prompt","message":"boom"}}`), []string{"invalid_prompt", "boom"}},
		{"duplicate call ID", rsEnd("completed", rsDoc("completed", call("dup", "a"), call("dup", "b"))), []string{"duplicate output item ID", "dup"}},
		{"conflicting duplicate call_id", rsEnd("completed", rsDoc("completed",
			`{"type":"function_call","id":"x","call_id":"a","name":"lookup","arguments":"{\"q\":1}"}`,
			`{"type":"function_call","id":"y","call_id":"a","name":"lookup","arguments":"{\"q\":2}"}`)), []string{"duplicate call_id"}},
		{"missing call_id", rsEnd("completed", rsDoc("completed", `{"type":"function_call","id":"x","name":"lookup","arguments":"{}"}`)), []string{"missing call_id"}},
		// response.cancelled is not terminal: the stream simply ends.
		{"cancelled is not terminal", rsEnd("cancelled", rsDoc("cancelled")), []string{"ended before terminal"}},
	} {
		for _, mode := range []rsMode{rsCall, rsStream} {
			t.Run(tc.name+"/"+string(mode), func(t *testing.T) {
				s := rsBackend(t, rsSSE(tc.event))
				mode.run(t, s.provider(128, nil, nil), rsHistory(rsUser("hi"))).fails(t, nil, tc.details...)
			})
		}
	}
}

// A refused reasoning replay is resent once without the stored records. The
// resend's record carries the suppression marker, and that is the only state.
func TestResponsesRefusalResendsOnce(t *testing.T) {
	for _, tc := range []struct {
		name    string
		refusal func() rsReply
	}{
		{"HTTP 400", func() rsReply {
			return rsJSON(400, `{"error":{"code":"invalid_encrypted_content","message":"could not be verified"}}`)
		}},
		{"stream error event", rsRefusal},
		{"stream failed event", func() rsReply {
			return rsSSE(rsEnd("failed", `{"status":"failed","error":{"code":"invalid_encrypted_content","message":"could not be verified"}}`))
		}},
	} {
		for _, mode := range []rsMode{rsCall, rsStream} {
			t.Run(tc.name+"/"+string(mode), func(t *testing.T) {
				s, p, req := rsRetained(t, nil, tc.refusal(), rsDone())
				mode.run(t, p, req).ok(t)
				s.history(1, rsFixtureUser, rsFixtureReason, rsFixtureCall, rsFixtureResult)
				s.history(2, rsFixtureUser, rsFixtureCall, rsFixtureResult)
				rsEqual(t, "POSTs", len(s.posts), 3)
			})
		}
	}
}

// No resend happens after a delta is published or for any other refusal code.
// Only the exact refusal code, before output, triggers the resend.
func TestResponsesNonResendableRefusals(t *testing.T) {
	t.Run("after output", func(t *testing.T) {
		s, p, req := rsRetained(t, nil, rsSSE(rsPreview, rsRefused))
		rsStream.run(t, p, req).fails(t, []llm.StreamEvent{{DeltaText: "preview"}}, "could not be verified")
		rsEqual(t, "POSTs", len(s.posts), 2)
	})
	t.Run("other code", func(t *testing.T) {
		s, p, req := rsRetained(t, nil, rsJSON(400, `{"error":{"code":"invalid_prompt","message":"bad input"}}`))
		rsStream.run(t, p, req).fails(t, nil, "bad input")
		rsEqual(t, "POSTs", len(s.posts), 2)
	})
}

// The refusal tombstone is the fallback message's own record. Each conversation
// carries its own, so a refusal in one cannot silence reasoning in another.
func TestResponsesRefusalTombstoneIsolatesConversations(t *testing.T) {
	s := rsBackend(t, rsFixture(t), rsRefusal(), rsResend(), rsFixture(t), rsDone())
	p := s.provider(128, nil, nil)
	rsFallen(t, s, p) // conversation A, refused and resent
	s.history(1, rsFixtureUser, rsFixtureReason, rsFixtureCall, rsFixtureResult)
	s.history(2, rsFixtureUser, rsFixtureCall, rsFixtureResult)

	b := rsSaved(t, rsStream.run(t, p, rsHistory(rsUser(rsAsk))).ok(t))
	rsStream.run(t, p, rsHistory(rsUser(rsAsk), b, rsFixtureTool())).ok(t)
	rsEqual(t, "POSTs", len(s.posts), 5)
	s.history(4, rsFixtureUser, rsFixtureReason, rsFixtureCall, rsFixtureResult)
}

// rsFallen runs the MiniMax turn and its refused continuation, which resends
// once. It returns the saved turn and the saved fallback message.
func rsFallen(t *testing.T, s *rsPeer, p llm.Provider) (llm.Message, llm.Message) {
	t.Helper()
	turn := rsSaved(t, rsStream.run(t, p, rsHistory(rsUser(rsAsk))).ok(t))
	fallback := rsSaved(t, rsStream.run(t, p, rsHistory(rsUser(rsAsk), turn, rsFixtureTool())).ok(t))
	rsEqual(t, "POSTs before the next turn", len(s.posts), 3)
	return turn, fallback
}

// After the resend, the next turn in the same conversation makes one request.
// Reasoning before the tombstone is dropped; the fallback's reasoning replays.
func TestResponsesRefusalTombstoneHoldsInConversation(t *testing.T) {
	s := rsBackend(t, rsFixture(t), rsRefusal(), rsResend(), rsDone())
	p := s.provider(128, nil, nil)
	turn, fallback := rsFallen(t, s, p)
	rsStream.run(t, p, rsHistory(rsUser(rsAsk), turn, rsFixtureTool(), fallback, rsUser("next"))).ok(t)
	rsEqual(t, "POSTs", len(s.posts), 4)
	s.history(3, rsFixtureUser, rsFixtureCall, rsFixtureResult, rsPostReason, rsLocalOK, rsNext)
}

// A restart has no in-memory state. The tombstone lives in the saved messages,
// so the next turn still makes one request with the fallback's reasoning.
func TestResponsesRefusalTombstoneSurvivesRestart(t *testing.T) {
	s := rsBackend(t, rsFixture(t), rsRefusal(), rsResend(), rsDone())
	turn, fallback := rsFallen(t, s, s.provider(128, nil, nil))
	restarted := s.provider(128, nil, nil)
	rsStream.run(t, restarted, rsHistory(rsUser(rsAsk), turn, rsFixtureTool(), fallback, rsUser("next"))).ok(t)
	rsEqual(t, "POSTs", len(s.posts), 4)
	s.history(3, rsFixtureUser, rsFixtureCall, rsFixtureResult, rsPostReason, rsLocalOK, rsNext)
}

// Replay is scoped to the key variable name. Another variable replays only the
// plain fields, and the stored record holds no key value.
func TestResponsesScopeMismatchReplaysLocally(t *testing.T) {
	t.Setenv("RS_KEY_A", "fixture-do-not-persist")
	t.Setenv("RS_KEY_B", "fixture-key-b")
	s, a, req := rsRetained(t, url.Values{"api_key_env": {"RS_KEY_A"}}, rsDone(), rsDone())
	rsStream.run(t, a, req).ok(t)
	s.history(1, rsFixtureUser, rsFixtureReason, rsFixtureCall, rsFixtureResult)

	data, err := json.Marshal(req.Messages[1].ProviderExtra)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "do-not-persist") {
		t.Fatalf("stored record holds a key value: %s", data)
	}
	b := s.provider(128, url.Values{"api_key_env": {"RS_KEY_B"}}, nil)
	rsStream.run(t, b, req).ok(t)
	s.history(2, rsFixtureUser, rsFixtureCall, rsFixtureResult)
}

// Frames may split at any byte and may use CRLF and comments. A realistic
// 96 KiB data line must arrive intact.
func TestResponsesSSEFraming(t *testing.T) {
	text := strings.Repeat("x", 96<<10)
	doc := rsDoc("completed", `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"`+text+`"}]}`)
	body := "data: {\"type\":\"response.reasoning_summary_text.delta\",\"delta\":\"thought\"}\r\n\r\n" +
		": keepalive\n\nevent: ignored\ndata: " + rsPreview + "\n\n" +
		"data: " + rsEnd("completed", doc) + "\n\n"
	s := rsBackend(t, rsReply{200, "text/event-stream", iotest.OneByteReader(strings.NewReader(body))})
	run := rsStream.run(t, s.provider(128, nil, nil), rsHistory(rsUser("hi")))
	rsEqual(t, "terminal text", run.ok(t).Content, text)
	rsEqual(t, "live deltas", run.events, []llm.StreamEvent{{DeltaThoughts: "thought"}, {DeltaText: "preview"}})
}

// A transient status is retried before any body is accepted.
func TestResponsesRetriesTransientStatus(t *testing.T) {
	s := rsBackend(t, rsJSON(429, "{}"), rsDone())
	rsStream.run(t, s.provider(128, nil, nil), rsHistory(rsUser("hi"))).ok(t)
	rsEqual(t, "POSTs", len(s.posts), 2)
}

// Options that manage the conversation server-side are rejected before any
// request is sent.
func TestResponsesRejectsStatefulOptions(t *testing.T) {
	for _, query := range []string{"store=true", "previous_response_id=r1", "background=true"} {
		q, err := url.ParseQuery(query)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := NewResponses(rsModel, 128, nil, q); err == nil {
			t.Errorf("%s accepted", query)
		}
	}
}

// A reasoning-only turn with no text or calls contributes no message of its
// own. When its record is out of scope, it is omitted rather than sent empty.
func TestResponsesReasoningOnlyOutOfScopeOmitsEmptyMessage(t *testing.T) {
	s := rsBackend(t, rsDone())
	p := s.provider(128, nil, nil)
	rec := responsesRecord{Endpoint: "https://other.test/v1/responses", Model: rsModel, ReasoningOnly: true,
		Reasoning: []json.RawMessage{json.RawMessage(`{"type":"reasoning","id":"rs_o","summary":[],"encrypted_content":"x"}`)}}
	rsStream.run(t, p, rsHistory(
		rsUser("a"),
		llm.Message{Role: llm.RoleAssistant, ProviderExtra: map[string]any{responsesChainKey: rec}},
		rsUser("b"),
	)).ok(t)
	s.history(0, `{"type":"message","role":"user","content":"a"}`, `{"type":"message","role":"user","content":"b"}`)
}

// A completed call with no arguments reports "{}", the same form replay sends.
func TestResponsesEmptyToolArgumentsNormalized(t *testing.T) {
	s := rsBackend(t, rsSSE(rsEnd("completed", rsDoc("completed",
		`{"type":"function_call","id":"fc1","call_id":"c1","name":"lookup","status":"completed"}`))))
	p := s.provider(128, nil, nil)
	out := rsStream.run(t, p, rsHistory(rsUser(rsAsk))).ok(t)
	rsEqual(t, "tool call", out.ToolCalls, []llm.ToolCall{{ID: "c1", Name: "lookup", Arguments: "{}"}})
}

// A response cut off mid tool call leaves an incomplete function_call item. It
// is not surfaced as a tool call, so the next turn must not replay it either:
// the API rejects a call that has no output to pair with.
func TestResponsesIncompleteToolCallIsNotReplayed(t *testing.T) {
	cut := `{"type":"function_call","id":"fc9","call_id":"c9","name":"lookup","arguments":"{\"q\":","status":"incomplete"}`
	s := rsBackend(t, rsSSE(rsEnd("incomplete", rsDoc("incomplete", cut))), rsDone())
	p := s.provider(128, nil, nil)
	out := rsStream.run(t, p, rsHistory(rsUser("look it up"))).ok(t)
	if len(out.ToolCalls) != 0 {
		t.Fatalf("incomplete call surfaced as a tool call: %+v", out.ToolCalls)
	}
	rsStream.run(t, p, rsHistory(rsUser("look it up"), rsSaved(t, out), rsUser("again"))).ok(t)
	input, _ := s.posts[1].json["input"].([]any)
	for _, item := range input {
		if m, _ := item.(map[string]any); m["type"] == "function_call" {
			t.Errorf("incomplete call replayed: %v", m)
		}
	}
}

// The live pin accepts a bare provider name or a comma list, and sends the
// array that OpenRouter's provider.order requires. A bare string is a 400.
func TestLiveProviderOrderIsArray(t *testing.T) {
	for in, want := range map[string]string{
		"Meta":           `["Meta"]`,
		"Meta, Together": `["Meta","Together"]`,
		`["Meta"]`:       `["Meta"]`,
	} {
		if got := liveProviderOrder(in); got != want {
			t.Errorf("liveProviderOrder(%q) = %s, want %s", in, got, want)
		}
	}
}

// liveProviderOrder turns the AMPLIO_OPENAI_RESPONSES_TEST_PROVIDER_ORDER value
// into the JSON array OpenRouter expects; a value that is already an array is
// passed through.
func liveProviderOrder(v string) string {
	if strings.HasPrefix(strings.TrimSpace(v), "[") {
		return v
	}
	var names []string
	for _, n := range strings.Split(v, ",") {
		if n = strings.TrimSpace(n); n != "" {
			names = append(names, n)
		}
	}
	b, _ := json.Marshal(names)
	return string(b)
}

// An incomplete response stopped by the content filter surfaces as a refusal
// with the filter as its category, on both the blocking and streaming paths.
func TestResponsesContentFilterIsRefusal(t *testing.T) {
	doc := `{"status":"incomplete","incomplete_details":{"reason":"content_filter"},"output":[]}`
	for _, mode := range []rsMode{rsCall, rsStream} {
		t.Run(string(mode), func(t *testing.T) {
			s := rsBackend(t, rsSSE(rsEnd("incomplete", doc)))
			out := mode.run(t, s.provider(128, nil, nil), rsHistory(rsUser("hi"))).ok(t)
			if out.Refusal == nil || out.Refusal.Category != "content_filter" {
				t.Errorf("refusal = %+v, want category content_filter", out.Refusal)
			}
		})
	}
}

// prompt_cache_key is sent only to the hosted OpenAI profile. A generic
// endpoint never receives it, even when the request carries a session ID.
func TestResponsesPromptCacheKeyIsHostedOnly(t *testing.T) {
	for _, tc := range []struct {
		name   string
		client url.Values
		want   any
	}{
		{"hosted endpoint sends the session key", url.Values{"base_url": {defaultBaseURL}}, "sess-fixture"},
		{"generic endpoint omits it", url.Values{"base_url": {"http://127.0.0.1:9/v1"}}, nil},
	} {
		for _, mode := range []rsMode{rsCall, rsStream} {
			t.Run(tc.name+"/"+string(mode), func(t *testing.T) {
				s := rsBackend(t, rsDone())
				req := rsHistory(rsUser("hi"))
				req.SessionID = "sess-fixture"
				mode.run(t, s.provider(128, tc.client, nil), req).ok(t)
				rsEqual(t, "prompt_cache_key", s.posts[0].json["prompt_cache_key"], tc.want)
			})
		}
	}
}

// An exact repeat of a message item (same ID, same text) is the provider
// repeating itself and is counted once. Different text under a repeated ID is
// not a repeat and still concatenates.
func TestResponsesRepeatedMessageIDs(t *testing.T) {
	msg := func(id, text string) string {
		return fmt.Sprintf(`{"type":"message","id":%q,"role":"assistant","content":[{"type":"output_text","text":%q}]}`, id, text)
	}
	for _, tc := range []struct {
		name  string
		items []string
		want  string
	}{
		{"exact repeat is counted once", []string{msg("m1", "A"), msg("m1", "A")}, "A"},
		{"different text under a repeated ID concatenates", []string{msg("m1", "A"), msg("m1", "B")}, "AB"},
	} {
		for _, mode := range []rsMode{rsCall, rsStream} {
			t.Run(tc.name+"/"+string(mode), func(t *testing.T) {
				s := rsBackend(t, rsSSE(rsEnd("completed", rsDoc("completed", tc.items...))))
				out := mode.run(t, s.provider(128, nil, nil), rsHistory(rsUser("hi"))).ok(t)
				rsEqual(t, "content", out.Content, tc.want)
			})
		}
	}
}

// An identical repeat of a function call (same call_id, name and arguments) is
// one call. The turn does not fail, and the call is not executed twice.
func TestResponsesIdenticalDuplicateCallIsDeduped(t *testing.T) {
	c := `{"type":"function_call","id":"fc1","call_id":"c1","name":"lookup","arguments":"{\"q\":1}"}`
	for _, mode := range []rsMode{rsCall, rsStream} {
		t.Run(string(mode), func(t *testing.T) {
			s := rsBackend(t, rsSSE(rsEnd("completed", rsDoc("completed", c, c))))
			out := mode.run(t, s.provider(128, nil, nil), rsHistory(rsUser("hi"))).ok(t)
			rsEqual(t, "tool calls", out.ToolCalls, []llm.ToolCall{{ID: "c1", Name: "lookup", Arguments: `{"q":1}`}})
		})
	}
}

// A transient error code before any output is retried once with the same body.
// After a published delta, or after the one retry, the error surfaces.
func TestResponsesInStreamTransientRetry(t *testing.T) {
	transient := `{"type":"error","code":"server_error","message":"boom"}`
	delta := `{"type":"response.output_text.delta","delta":"x"}`
	for _, tc := range []struct {
		name      string
		replies   func() []rsReply // fresh per subtest: a reply's body is read once
		fails     bool
		delivered []llm.StreamEvent // what the streaming path hands out before the error
		posts     int
	}{
		{"pre-output transient is retried once", func() []rsReply { return []rsReply{rsSSE(transient), rsDone()} }, false, nil, 2},
		{"transient after a delta is not retried", func() []rsReply { return []rsReply{rsSSE(delta, transient)} }, true, []llm.StreamEvent{{DeltaText: "x"}}, 1},
		{"transient twice fails after one retry", func() []rsReply { return []rsReply{rsSSE(transient), rsSSE(transient)} }, true, nil, 2},
	} {
		for _, mode := range []rsMode{rsCall, rsStream} {
			t.Run(tc.name+"/"+string(mode), func(t *testing.T) {
				s := rsBackend(t, tc.replies()...)
				r := mode.run(t, s.provider(128, nil, nil), rsHistory(rsUser("hi")))
				if tc.fails {
					want := tc.delivered
					if mode == rsCall {
						want = nil // the blocking path does not expose deltas
					}
					r.fails(t, want, "server_error")
				} else {
					r.ok(t)
				}
				rsEqual(t, "POSTs", len(s.posts), tc.posts)
			})
		}
	}
}
