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

package anthropic

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"amplio/internal/llm"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
)

// staleBody is the documented 400 for a block whose prefix changed, on a
// request without the beta header: it names block_binding and the beta, as a
// refusal does.
const staleBody = `{"type":"error","error":{"type":"invalid_request_error","message":"messages.1.content.0: Invalid ` +
	"`signature` in `thinking` block. The block is bound to a different conversation. Remove the block, or set " +
	"`thinking.block_binding.prefix_mismatch_behavior` to \\\"drop_block\\\". That setting requires the " +
	"`thinking-binding-controls-2026-08-01` value in the `anthropic-beta` header." + `"}}`

// refusedBody is the documented 400 for block_binding sent without the beta
// header (or to a backend that doesn't know it).
const refusedBody = `{"type":"error","error":{"type":"invalid_request_error","message":"thinking.adaptive.block_binding: Extra inputs are not permitted"}}`

// fakeAPI is an Anthropic backend that treats every block signed "old…" as
// bound to a different conversation. With supportsDropBlock it honours the
// drop_block beta; without it, it rejects the setting as the API does when the
// beta is missing.
type fakeAPI struct {
	supportsDropBlock bool
	// midStream sends the rejection as an error event after a first delta.
	midStream bool

	mu       sync.Mutex
	bodies   []string
	betas    []string // each request's anthropic-beta header
	rejected int
}

func (f *fakeAPI) provider(t *testing.T, adaptive bool) *provider {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	client := anthropic.NewClient(option.WithBaseURL(srv.URL), option.WithAPIKey("test"), option.WithMaxRetries(0))
	return &provider{client: client, model: "claude-opus-5-5", maxTokens: 1024, adaptive: adaptive}
}

func (f *fakeAPI) serve(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	body := string(raw)
	dropBlock := strings.Contains(body, `"prefix_mismatch_behavior":"drop_block"`)
	f.mu.Lock()
	f.bodies = append(f.bodies, body)
	beta := r.Header.Get("anthropic-beta")
	f.betas = append(f.betas, beta)
	reject := ""
	switch {
	case dropBlock && (!f.supportsDropBlock || !strings.Contains(beta, dropBlockBeta)):
		reject = refusedBody
	case !dropBlock && strings.Contains(body, `"signature":"old`):
		reject = staleBody
	}
	if reject != "" {
		f.rejected++
	}
	f.mu.Unlock()
	switch {
	case reject != "" && f.midStream:
		w.Header().Set("Content-Type", "text/event-stream")
		turn := sseTurn("partial", "end_turn", "null")
		fmt.Fprint(w, turn[:strings.Index(turn, "event: content_block_stop")])
		fmt.Fprintf(w, "event: error\ndata: %s\n\n", reject)
	case reject != "":
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, reject)
	default:
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, sseTurn("ok", "end_turn", "null"))
	}
}

func (f *fakeAPI) counts() (requests, rejected int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.bodies), f.rejected
}

// betaHeaders returns each request's anthropic-beta header, in order.
func (f *fakeAPI) betaHeaders() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.betas...)
}

func (f *fakeAPI) lastBody() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.bodies[len(f.bodies)-1]
}

func thinkingExtra(sig string) map[string]any {
	return map[string]any{preserveThinkingKey: []map[string]string{
		{"type": "thinking", "thinking": "hmm", "signature": sig},
	}}
}

// settledHistory: every old block sits before the last user message.
func settledHistory() []llm.Message {
	return []llm.Message{
		{Role: llm.RoleUser, Content: "do it"},
		{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "c1", Name: "bash", Arguments: `{}`}}, ProviderExtra: thinkingExtra("old-1")},
		{Role: llm.RoleToolResult, ToolCallID: "c1", Content: "done"},
		{Role: llm.RoleAssistant, Content: "finished", ProviderExtra: thinkingExtra("old-2")},
		{Role: llm.RoleUser, Content: "hi"},
	}
}

func drain(t *testing.T, p *provider, req llm.Request) (*llm.Response, error) {
	t.Helper()
	st, err := p.Stream(t.Context(), req)
	if err != nil {
		return nil, err
	}
	defer st.Close()
	for st.Next() {
	}
	if err := st.Err(); err != nil {
		return nil, err
	}
	return st.Response(), nil
}

// send runs one request on path ("Call" or "Stream").
func send(t *testing.T, p *provider, path string, req llm.Request) (*llm.Response, error) {
	t.Helper()
	if path == "Stream" {
		return drain(t, p, req)
	}
	return p.Call(t.Context(), req)
}

func TestStaleThinking_StripRecoversAndSticks(t *testing.T) {
	for _, path := range []string{"Call", "Stream"} {
		t.Run(path, func(t *testing.T) {
			f := &fakeAPI{}
			p := f.provider(t, false)
			req := llm.Request{SessionID: "s1", Messages: settledHistory()}
			var notices []string
			for i := range 2 {
				resp, err := send(t, p, path, req)
				if err != nil || resp.Content != "ok" {
					t.Fatalf("request %d: got %+v, %v; want ok", i, resp, err)
				}
				notices = append(notices, resp.Notice)
			}
			if requests, rejected := f.counts(); requests != 3 || rejected != 1 {
				t.Errorf("requests=%d rejected=%d, want 3 and 1 (one rejection, then remembered)", requests, rejected)
			}
			if !strings.Contains(notices[0], "(2 so far)") || notices[1] != "" {
				t.Errorf("notices = %q, want one naming 2 blocks, then none", notices)
			}
		})
	}
}

func TestStaleThinking_DropBlockWhenAdaptive(t *testing.T) {
	f := &fakeAPI{supportsDropBlock: true}
	p := f.provider(t, true)
	req := llm.Request{SessionID: "s1", Messages: settledHistory()}
	first, err := p.Call(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	second, err := p.Call(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if _, rejected := f.counts(); rejected != 1 {
		t.Errorf("rejected = %d, want 1", rejected)
	}
	if !strings.Contains(first.Notice, "asks the API to drop") || second.Notice != "" {
		t.Errorf("notices = %q, %q; want the drop_block notice once", first.Notice, second.Notice)
	}
	// The API drops the blocks itself, so they are still sent.
	if body := f.lastBody(); !strings.Contains(body, `"signature":"old-1"`) || !strings.Contains(body, "drop_block") {
		t.Errorf("remembered request should keep the blocks and ask for drop_block:\n%s", body)
	}
}

// The beta header goes only on requests that set drop_block: a session's from
// its retry on, never another session's, and never on the strip path.
func TestStaleThinking_BetaHeaderOnlyWithDropBlock(t *testing.T) {
	f := &fakeAPI{supportsDropBlock: true}
	p := f.provider(t, true)
	other := []llm.Message{{Role: llm.RoleUser, Content: "hi"}}
	for _, req := range []llm.Request{
		{SessionID: "a", Messages: settledHistory()}, // rejected, then retried with drop_block
		{SessionID: "a", Messages: settledHistory()},
		{SessionID: "b", Messages: other},
	} {
		if _, err := p.Call(t.Context(), req); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := f.betaHeaders(), []string{"", dropBlockBeta, dropBlockBeta, ""}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("anthropic-beta per request = %q, want %q", got, want)
	}

	f = &fakeAPI{}
	p = f.provider(t, false)
	for range 2 {
		if _, err := p.Call(t.Context(), llm.Request{SessionID: "a", Messages: settledHistory()}); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := f.betaHeaders(), []string{"", "", ""}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("strip path: anthropic-beta per request = %q, want %q", got, want)
	}
}

func TestStaleThinking_DropBlockRefusedFallsBackToStrip(t *testing.T) {
	f := &fakeAPI{supportsDropBlock: false}
	p := f.provider(t, true)
	resp, err := p.Call(t.Context(), llm.Request{SessionID: "s1", Messages: settledHistory()})
	if err != nil {
		t.Fatal(err)
	}
	// stale 400, drop_block refused, then stripped.
	if requests, rejected := f.counts(); requests != 3 || rejected != 2 {
		t.Errorf("requests=%d rejected=%d, want 3 and 2", requests, rejected)
	}
	if !strings.Contains(resp.Notice, "left out") {
		t.Errorf("notice = %q, want the strip notice", resp.Notice)
	}
	// Another session doesn't try drop_block again.
	if _, err := p.Call(t.Context(), llm.Request{SessionID: "s2", Messages: settledHistory()}); err != nil {
		t.Fatal(err)
	}
	if _, rejected := f.counts(); rejected != 3 {
		t.Errorf("rejected = %d after s2, want 3 (one stale 400, no drop_block attempt)", rejected)
	}
}

// Blocks written after recovery are replayed; only the rejected ones are left out.
func TestStaleThinking_KeepsBlocksWrittenAfterRecovery(t *testing.T) {
	f := &fakeAPI{}
	p := f.provider(t, false)
	msgs := settledHistory()
	if _, err := p.Call(t.Context(), llm.Request{SessionID: "s1", Messages: msgs}); err != nil {
		t.Fatal(err)
	}
	msgs = append(msgs,
		llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "c2", Name: "bash", Arguments: `{}`}}, ProviderExtra: thinkingExtra("new-1")},
		llm.Message{Role: llm.RoleToolResult, ToolCallID: "c2", Content: "done"},
		llm.Message{Role: llm.RoleUser, Content: "next"},
	)
	resp, err := p.Call(t.Context(), llm.Request{SessionID: "s1", Messages: msgs})
	if err != nil || resp.Notice != "" {
		t.Fatalf("got notice %q, err %v; want a plain success", resp.Notice, err)
	}
	body := f.lastBody()
	if !strings.Contains(body, `"signature":"new-1"`) || strings.Contains(body, `"signature":"old-`) {
		t.Errorf("want new-1 replayed and the old blocks left out:\n%s", body)
	}
}

// An old block inside the in-flight tool loop is left out with the others, in
// one retry: keeping it would only earn a second rejection.
func TestStaleThinking_StripsAllBlocksAtOnce(t *testing.T) {
	f := &fakeAPI{}
	p := f.provider(t, false)
	msgs := append(settledHistory(),
		llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "c2", Name: "bash", Arguments: `{}`}}, ProviderExtra: thinkingExtra("old-3")},
		llm.Message{Role: llm.RoleToolResult, ToolCallID: "c2", Content: "done"},
	)
	resp, err := drain(t, p, llm.Request{SessionID: "s2", Messages: msgs})
	if err != nil || resp.Content != "ok" {
		t.Fatalf("Stream: got %+v, %v; want ok", resp, err)
	}
	if requests, rejected := f.counts(); requests != 2 || rejected != 1 {
		t.Errorf("requests=%d rejected=%d, want 2 and 1", requests, rejected)
	}
	if !strings.Contains(resp.Notice, "(3 so far)") {
		t.Errorf("notice = %q, want one notice naming 3 blocks", resp.Notice)
	}
}

// A rejection that leaving out every block didn't cure is returned.
func TestStaleThinking_GivesUpWithNothingLeftToLeaveOut(t *testing.T) {
	var requests int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, staleBody)
	}))
	t.Cleanup(srv.Close)
	client := anthropic.NewClient(option.WithBaseURL(srv.URL), option.WithAPIKey("test"), option.WithMaxRetries(0))
	p := &provider{client: client, model: "m", maxTokens: 1}
	if _, err := p.Call(t.Context(), llm.Request{SessionID: "s", Messages: settledHistory()}); !isStaleThinking(err) {
		t.Errorf("err = %v, want the stale-thinking rejection", err)
	}
	if requests != 2 {
		t.Errorf("requests = %d, want 2 (the rejection, then one retry without the blocks)", requests)
	}
}

func TestStaleThinking_NoticePerSession(t *testing.T) {
	f := &fakeAPI{}
	p := f.provider(t, false)
	var got []bool
	for _, sid := range []string{"a", "b", "a", "b"} {
		resp, err := p.Call(t.Context(), llm.Request{SessionID: sid, Messages: settledHistory()})
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, resp.Notice != "")
	}
	if want := []bool{true, true, false, false}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("notice per request (a, b, a, b) = %v, want %v", got, want)
	}
}

// Once an event has reached the caller, a rejection is returned, not retried.
func TestStaleThinking_NoRetryAfterFirstEvent(t *testing.T) {
	f := &fakeAPI{midStream: true}
	p := f.provider(t, false)
	_, err := drain(t, p, llm.Request{SessionID: "s", Messages: settledHistory()})
	if !isStaleThinking(err) {
		t.Fatalf("err = %v, want the stale-thinking rejection surfaced", err)
	}
	if requests, _ := f.counts(); requests != 1 {
		t.Errorf("requests = %d, want 1", requests)
	}
}

func TestStaleThinking_OtherErrorsNotRetried(t *testing.T) {
	for _, c := range []struct{ typ, msg string }{
		{"invalid_request_error", "something else"},
		// A modified block: same prefix, a different error.
		{"invalid_request_error", "messages.1.content.0: Invalid `signature` in `thinking` block"},
		// The phrase, on an error of another type.
		{"api_error", "The block is bound to a different conversation"},
	} {
		msg := c.msg
		var requests int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests++
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprintf(w, `{"type":"error","error":{"type":%q,"message":%q}}`, c.typ, msg)
		}))
		client := anthropic.NewClient(option.WithBaseURL(srv.URL), option.WithAPIKey("test"), option.WithMaxRetries(0))
		p := &provider{client: client, model: "m", maxTokens: 1, adaptive: true}
		if _, err := p.Call(t.Context(), llm.Request{SessionID: "s", Messages: settledHistory()}); err == nil {
			t.Errorf("%q: want an error", msg)
		}
		if requests != 1 {
			t.Errorf("%q: requests = %d, want 1", msg, requests)
		}
		srv.Close()
	}
}

// A request that lost a race retries with the winner's remedy and changes nothing.
func TestStaleThinking_RacingEscalationKeepsTheWinner(t *testing.T) {
	f := &fakeAPI{}
	p := f.provider(t, false)
	rec := p.recoveryFor("s")
	tried := rec.snapshot()
	rec, ok := p.escalate("s", rec, tried, settledHistory(), apiError(t, p))
	if !ok {
		t.Fatal("first escalation refused")
	}
	won := rec.snapshot()
	if _, ok := p.escalate("s", rec, tried, settledHistory(), apiError(t, p)); !ok {
		t.Fatal("the loser should retry")
	}
	if got := rec.snapshot(); got.gen != won.gen || len(got.stale) != len(won.stale) {
		t.Errorf("remedy moved from %+v to %+v", won, got)
	}
}

// apiError gets a real stale-thinking *anthropic.Error from the fake backend.
func apiError(t *testing.T, p *provider) error {
	t.Helper()
	_, err := p.call(t.Context(), llm.Request{Messages: settledHistory()}, remedy{})
	if !isStaleThinking(err) {
		t.Fatalf("setup: err = %v", err)
	}
	return err
}

func TestRemedyStrip_DoesNotMutate(t *testing.T) {
	msgs := settledHistory()
	r := remedy{stale: withBlocks(nil, msgs)}
	out := r.strip(msgs)
	for i := range out {
		if len(thinkingBlocks(out[i].ProviderExtra)) != 0 {
			t.Errorf("out[%d] still has thinking", i)
		}
	}
	if len(thinkingBlocks(msgs[1].ProviderExtra)) != 1 {
		t.Error("input was mutated")
	}
}
