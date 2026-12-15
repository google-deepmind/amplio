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

package eventloop

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"amplio/internal/db"
	"amplio/internal/event"
	"amplio/internal/llm"
	"amplio/internal/tool"
	"amplio/internal/workspace/plain"
)

// A provider's Notice is recorded once, as a provider_notice SystemEvent after
// the turn it came with.
func TestEventLoop_ProviderNoticeRecorded(t *testing.T) {
	store, runID, registry := testSetup(t)
	mock := &llm.MockProvider{
		Model:     "test-model",
		Responses: []llm.Response{{Content: "done", Notice: "thinking left out"}},
	}
	ag := newT(testCfg{
		RunID: runID, SessionID: "main-agent", Task: "q",
		SystemPrompt: "sp", LLM: mock, Store: store, Registry: registry,
		Tools: []*tool.Tool{}, Workspace: plain.New("/tmp"),
	})
	_ = ag.Run(t.Context()) // how the run ends is not under test

	events, err := store.GetEvents(t.Context(), runID, "main-agent", db.EventFilter{})
	if err != nil {
		t.Fatal(err)
	}
	var notices []db.EventRecord
	turnStep := -1
	for _, e := range events {
		switch ev := e.Event.(type) {
		case *event.SystemEvent:
			if ev.Marker == event.MarkerProviderNotice {
				notices = append(notices, e)
			}
		case *event.AssistantEvent:
			if ev.Content == "done" {
				turnStep = e.Step
			}
		}
	}
	if len(notices) != 1 {
		t.Fatalf("got %d provider notices, want 1", len(notices))
	}
	if n := notices[0]; n.Event.(*event.SystemEvent).Content != "thinking left out" || n.Step != turnStep+1 {
		t.Errorf("notice %q at step %d, want %q at step %d (right after the turn)",
			n.Event.(*event.SystemEvent).Content, n.Step, "thinking left out", turnStep+1)
	}
}

// The notice must not change what precedes the turn it came with: Anthropic
// rejects that turn's thinking block if anything ahead of it changed.
func TestEventLoop_ProviderNoticeKeepsHistoryAppendOnly(t *testing.T) {
	store, runID, registry := testSetup(t)
	work := &tool.Tool{Name: "work", Description: "work", ParamType: &struct{}{},
		Execute: func(context.Context, json.RawMessage) (*tool.Result, error) {
			return &tool.Result{Content: "worked"}, nil
		}}
	mock := &llm.MockProvider{
		Model: "test-model",
		Responses: []llm.Response{
			{ToolCalls: []llm.ToolCall{{ID: "c1", Name: "work", Arguments: `{}`}}, Notice: "thinking left out",
				ProviderExtra: map[string]any{"anthropic.thinking_blocks": []map[string]string{{"type": "thinking", "signature": "new-1"}}}},
			{Content: "done"},
		},
	}
	ag := newT(testCfg{
		RunID: runID, SessionID: "main-agent", Task: "q",
		SystemPrompt: "sp", LLM: mock, Store: store, Registry: registry,
		Tools: []*tool.Tool{work}, Workspace: plain.New("/tmp"),
	})
	_ = ag.Run(t.Context())

	reqs := mock.Recorded()
	if len(reqs) < 2 {
		t.Fatalf("got %d requests, want at least 2", len(reqs))
	}
	r1, r2 := reqs[0].Messages, reqs[1].Messages
	if len(r2) <= len(r1) || !reflect.DeepEqual(r2[:len(r1)], r1) {
		t.Fatalf("request 1's history is not a prefix of request 2's:\n1: %+v\n2: %+v", r1, r2)
	}
	if got := r2[len(r1)]; got.Role != llm.RoleAssistant || len(got.ToolCalls) != 1 {
		t.Errorf("request 2 continues with %s %.40q, want the noticed assistant turn", got.Role, got.Content)
	}
}

// A provider notice after the final reply doesn't hide it from crash recovery:
// the agent resumes at rest and concludes without calling the LLM.
func TestEventLoop_ResumeAtRestBehindProviderNotice(t *testing.T) {
	store, runID, registry := testSetup(t)
	ctx := t.Context()

	_ = store.CreateSession(ctx, db.SessionRecord{RunID: runID, SessionID: "agent", Status: db.SessionOngoing})
	_ = store.AppendEventAtStep(ctx, runID, "agent", 1, &event.AssistantEvent{Content: "final answer"})
	seedResumeStep(t, store, runID, "agent")
	_ = store.AppendEventAtStep(ctx, runID, "agent", 2,
		&event.SystemEvent{Content: "thinking left out", Marker: event.MarkerProviderNotice})

	mock := &llm.MockProvider{Model: "test", Responses: []llm.Response{{Content: "SHOULD NOT BE CALLED"}}}
	ag := newT(testCfg{
		RunID: runID, SessionID: "agent", LLM: mock, Store: store,
		Registry: registry, Tools: []*tool.Tool{}, Workspace: plain.New("/tmp"),
	})
	if err := ag.Run(ctx); err != nil {
		t.Fatal(err)
	}

	if mock.CallCount() != 0 {
		t.Errorf("LLM called %d times, want 0 (at-rest finalize)", mock.CallCount())
	}
	if sess, _ := store.GetSession(ctx, runID, "agent"); sess.Status != db.SessionConcluded {
		t.Errorf("status: %q, want concluded", sess.Status)
	}
}
