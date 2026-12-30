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

package compaction

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"amplio/internal/db"
	"amplio/internal/db/sqlite"
	"amplio/internal/event"
	"amplio/internal/llm"
)

// hqMock returns a fixed summary on its first (no-tool) turn, ending the loop.
type hqMock struct {
	out      string
	gotTask  string
	captured bool
}

func (m *hqMock) Call(_ context.Context, req llm.Request) (*llm.Response, error) {
	if !m.captured {
		for _, msg := range req.Messages {
			if msg.Role == llm.RoleUser {
				m.gotTask = msg.Content
			}
		}
		m.captured = true
	}
	return &llm.Response{Content: m.out}, nil
}
func (*hqMock) Stream(context.Context, llm.Request) (llm.Stream, error) { return nil, nil }
func (*hqMock) ModelID() string                                         { return "mock-hq" }
func (*hqMock) MaxTokens() int                                          { return 1000 }

func seed(t *testing.T) (db.Store, string) {
	t.Helper()
	ctx := context.Background()
	s, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	runID := db.NewRunID()
	if err := s.CreateRun(ctx, db.RunRecord{RunID: runID, CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateSession(ctx, db.SessionRecord{RunID: runID, SessionID: "s1", Status: db.SessionOngoing, CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	_, _ = s.AppendEvent(ctx, runID, "s1", &event.SystemEvent{Content: "SYS"})
	_, _ = s.AppendEvent(ctx, runID, "s1", &event.UserEvent{Content: "TASK: investigate Y"})
	_, _ = s.AdvanceStep(ctx, runID, "s1")
	_, _ = s.AppendEvent(ctx, runID, "s1", &event.AssistantEvent{Content: "did step 1"})
	_, _ = s.AdvanceStep(ctx, runID, "s1")
	_, _ = s.AppendEvent(ctx, runID, "s1", &event.AssistantEvent{Content: "did step 2"})
	return s, runID
}

func TestCompact_ReturnsSummaryWithCuratedView(t *testing.T) {
	s, runID := seed(t)
	hq := &hqMock{out: "  I summarized the work.  "}

	out, err := Compact(context.Background(), Deps{Store: s, HQ: hq, RunID: runID, SessionID: "s1"}, 2)
	if err != nil {
		t.Fatal(err)
	}
	// The LLM prose is trimmed and leads the output.
	if !strings.HasPrefix(out, "I summarized the work.") {
		t.Errorf("summary should start with the trimmed prose, got %q", out)
	}
	// The prose is augmented with the deterministic recent-activity trace: the
	// open phase (steps 1-2, unphased) renders under the header.
	if !strings.Contains(out, "RECENT ACTIVITY") || !strings.Contains(out, "did step 2") {
		t.Errorf("summary missing the structured recent-activity trace:\n%s", out)
	}
	// The summarizer must have been seeded with the curated view (the task).
	if !strings.Contains(hq.gotTask, "TASK: investigate Y") {
		t.Errorf("curated view not seeded into task prompt:\n%s", hq.gotTask)
	}
}

func TestCompact_DrillDownRespectsBoundary(t *testing.T) {
	s, runID := seed(t)
	hq := &llm.MockProvider{Responses: []llm.Response{
		{ToolCalls: []llm.ToolCall{
			{ID: "open", Name: "session_steps", Arguments: `{"session_id":"s1"}`},
			{ID: "page", Name: "session_steps", Arguments: `{"session_id":"s1","start_step":1,"end_step":2,"full":true,"cursor":"start"}`},
		}},
		{Content: "Summary."},
	}}
	if _, err := Compact(t.Context(), Deps{Store: s, HQ: hq, RunID: runID, SessionID: "s1"}, 1); err != nil {
		t.Fatal(err)
	}
	calls := hq.Recorded()
	if len(calls) != 2 {
		t.Fatalf("got %d calls, want 2", len(calls))
	}
	var results int
	for _, msg := range calls[1].Messages {
		if msg.Role == llm.RoleToolResult {
			results++
			if msg.ToolCallID == "page" && !strings.HasPrefix(msg.Content, "next=end\n") {
				t.Errorf("expected one complete page, got %q", msg.Content)
			}
			if msg.IsError || !strings.Contains(msg.Content, "did step 1") || strings.Contains(msg.Content, "did step 2") {
				t.Errorf("wanted only history through step 1, got %q", msg.Content)
			}
		}
	}
	if results != 2 {
		t.Errorf("got %d tool results, want 2", results)
	}
}

func TestCompact_EmptySummaryIsError(t *testing.T) {
	s, runID := seed(t)
	hq := &hqMock{out: "   "}
	if _, err := Compact(context.Background(), Deps{Store: s, HQ: hq, RunID: runID, SessionID: "s1"}, 2); err == nil {
		t.Fatal("expected an error for an empty summary")
	}
}

// drillingHQ calls session_steps whenever it may, and writes its summary only
// when tool calls are disabled: the summarizer that used to exhaust the loop.
type drillingHQ struct{ calls, forced int }

func (m *drillingHQ) Call(_ context.Context, req llm.Request) (*llm.Response, error) {
	m.calls++
	if req.DisableToolCalls {
		m.forced++
		return &llm.Response{Content: "Summary written on the forced final turn."}, nil
	}
	return &llm.Response{ToolCalls: []llm.ToolCall{{
		ID: fmt.Sprintf("tc%d", m.calls), Name: "session_steps", Arguments: `{"session_id":"s1","start_step":1,"end_step":1}`,
	}}}, nil
}
func (*drillingHQ) Stream(context.Context, llm.Request) (llm.Stream, error) { return nil, nil }
func (*drillingHQ) ModelID() string                                         { return "mock-hq" }
func (*drillingHQ) MaxTokens() int                                          { return 1000 }

func TestCompact_SummarizerThatKeepsDrillingStillProducesSummary(t *testing.T) {
	s, runID := seed(t)
	hq := &drillingHQ{}

	out, err := Compact(context.Background(), Deps{Store: s, HQ: hq, RunID: runID, SessionID: "s1"}, 2)

	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if !strings.HasPrefix(out, "Summary written on the forced final turn.") {
		t.Errorf("summary = %q, want the forced-final-turn prose", out)
	}
	if hq.calls != maxIterations || hq.forced != 1 {
		t.Errorf("calls=%d forced=%d, want %d calls with exactly the last one forced", hq.calls, hq.forced, maxIterations)
	}
}
