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

package inspect

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"amplio/internal/db"
	"amplio/internal/db/sqlite"
	"amplio/internal/event"
	"amplio/internal/util"
)

func seedSession(t *testing.T, s db.Store) (string, string) {
	t.Helper()
	ctx := context.Background()
	runID := db.NewRunID()
	must(t, s.CreateRun(ctx, db.RunRecord{RunID: runID, CreatedAt: time.Now().UTC()}))
	must(t, s.CreateSession(ctx, db.SessionRecord{RunID: runID, SessionID: "s1", Status: db.SessionOngoing, CreatedAt: time.Now().UTC()}))

	// step 0 bootstrap: system prompt + task.
	must(t, appended(s.AppendEvent(ctx, runID, "s1", &event.SystemEvent{Content: "SYS", Marker: event.MarkerSystemPrompt})))
	must(t, appended(s.AppendEvent(ctx, runID, "s1", &event.UserEvent{Content: "TASK: build the thing"})))
	// steps 1..5.
	for i, content := range []string{"a1-explore", "a2-explore", "a3-explore", "a4 SECRET_PATH=/data/foo", ""} {
		_, err := s.AdvanceStep(ctx, runID, "s1")
		must(t, err)
		if i == 4 {
			must(t, appended(s.AppendEvent(ctx, runID, "s1", &event.UserEvent{Content: "raw tail message"})))
			continue
		}
		must(t, appended(s.AppendEvent(ctx, runID, "s1", &event.AssistantEvent{Content: content})))
	}

	// Observations: a closed phase over steps 1-3, a step summary for step 4.
	mkStep := func(n int) *int { return &n }
	must(t, s.AppendObservation(ctx, db.ObservationRecord{
		ObsID: "phase-s1-3", RunID: runID, Kind: "phase_summary", SessionID: "s1", Step: mkStep(3),
		Data:      map[string]any{"title": "Exploration", "summary": "explored the codebase", "start_step": 1, "end_step": 3},
		CreatedAt: time.Now().UTC(),
	}))
	must(t, s.AppendObservation(ctx, db.ObservationRecord{
		ObsID: "step-s1-4", RunID: runID, Kind: "step_summary", SessionID: "s1", Step: mkStep(4),
		Data:      map[string]any{"summary": "ran experiment a4"},
		CreatedAt: time.Now().UTC(),
	}))
	must(t, s.SetLastSummarizedStep(ctx, runID, "s1", 4))
	must(t, s.SetLastPhasedStep(ctx, runID, "s1", 3))
	return runID, "s1"
}

func TestRenderSessionTree(t *testing.T) {
	now := time.Now()
	mk := func(id, parent, status, task string, statusAge time.Duration) db.SessionRecord {
		return db.SessionRecord{
			SessionID: id, ParentID: parent, Status: status, AgentType: "standard_agent",
			Task: task, StatusChangedAt: now.Add(-statusAge),
		}
	}
	// Tree: root(ongoing) -> midA(concluded long ago) -> leaf(ongoing)
	//                     -> crashedKid(crashed long ago, leaf)
	// created_at order is the slice order (ListSessions guarantees it).
	sessions := []db.SessionRecord{
		mk("root", "", db.SessionOngoing, "root task", 0),
		mk("midA", "root", db.SessionConcluded, "midA task here", 3*time.Hour),
		mk("leaf", "midA", db.SessionOngoing, "leaf task here", 0),
		mk("crashedKid", "root", db.SessionCrashed, "crashed task here", 3*time.Hour),
	}

	out := renderSessionTree("run1", sessions, now)

	// EVERY session is shown — including the long-finished + crashed ones (the
	// agent must never lose track of a spawned child). No hidden footer.
	for _, want := range []string{"root", "midA", "leaf", "crashedKid"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing session %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "hidden") {
		t.Errorf("nothing should be hidden now:\n%s", out)
	}

	// Inactive sessions are condensed: tagged [inactive] and their task omitted;
	// active sessions keep their task.
	if !strings.Contains(out, "[inactive]") {
		t.Errorf("long-finished sessions should be tagged [inactive]:\n%s", out)
	}
	if strings.Contains(out, "midA task here") || strings.Contains(out, "crashed task here") {
		t.Errorf("inactive session tasks should be omitted:\n%s", out)
	}
	if !strings.Contains(out, "leaf task here") || !strings.Contains(out, "root task") {
		t.Errorf("active session tasks should be shown:\n%s", out)
	}

	// Tree order: leaf (under midA) renders after midA; crashedKid after that.
	if strings.Index(out, "leaf") < strings.Index(out, "midA") {
		t.Errorf("leaf should render under midA:\n%s", out)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// appended discards the event id AppendEvent now returns, leaving just the
// error so it composes with must(t, ...) in the common test case.
func appended(_ string, err error) error { return err }

func openMem(t *testing.T) db.Store {
	t.Helper()
	s, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestLayeredSummary_Layers(t *testing.T) {
	s := openMem(t)
	runID, sid := seedSession(t, s)

	out, err := LayeredSummary(context.Background(), s, runID, sid, -1)
	if err != nil {
		t.Fatal(err)
	}

	// Task, the closed phase summary, the step-4 summary (as the open-phase
	// header), and the raw tail are all present.
	for _, want := range []string{"TASK: build the thing", "explored the codebase", "ran experiment a4", "raw tail message"} {
		if !strings.Contains(out, want) {
			t.Errorf("layered summary missing %q\n---\n%s", want, out)
		}
	}
	// Steps folded into a CLOSED phase (1-3) are represented only by the phase
	// summary — their raw assistant turns must not leak.
	if strings.Contains(out, "a2-explore") {
		t.Errorf("layered summary leaked raw content of a closed phase\n---\n%s", out)
	}
	// Steps in the OPEN phase within the last N show their economical body even
	// when summarized: step 4's raw text is shown under its summary header.
	if !strings.Contains(out, "SECRET_PATH") {
		t.Errorf("recent summarized open-phase step should show its body\n---\n%s", out)
	}
}

func TestLayeredSummary_PriorCompactionAnchored(t *testing.T) {
	ctx := context.Background()
	s := openMem(t)
	runID, sid := seedSession(t, s)

	// Compact through step 3: steps 1-3 fold into the summary; steps 4-5 carry.
	if _, err := s.CompactContext(ctx, runID, sid, 3, "PRIOR MEMORY: I explored and found X"); err != nil {
		t.Fatal(err)
	}

	out, err := LayeredSummary(ctx, s, runID, sid, -1)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "EARLIER CONTEXT") || !strings.Contains(out, "PRIOR MEMORY: I explored and found X") {
		t.Errorf("expected prior compaction anchored as EARLIER CONTEXT\n---\n%s", out)
	}
	// The pre-boundary phase (steps 1-3) is now folded into the prior summary and
	// must not be re-rendered.
	if strings.Contains(out, "explored the codebase") {
		t.Errorf("pre-boundary phase should be subsumed by prior summary\n---\n%s", out)
	}
	// Post-boundary tail survives.
	if !strings.Contains(out, "raw tail message") {
		t.Errorf("post-boundary tail missing\n---\n%s", out)
	}
}

func TestCrossRunInspection(t *testing.T) {
	s := openMem(t)
	runA, _ := seedSession(t, s)
	runB, _ := seedSession(t, s)
	deps := &Deps{Store: s, RunID: runA}
	ctx := context.Background()

	list := SessionList(deps)
	// Default → current run (A), not B.
	if r := list.ParseAndExecute(ctx, `{}`); !strings.Contains(r.Content, runA) || strings.Contains(r.Content, runB) {
		t.Errorf("default list should target runA, got:\n%s", r.Content)
	}
	// run_id override → run B.
	if r := list.ParseAndExecute(ctx, `{"run_id":"`+runB+`"}`); !strings.Contains(r.Content, runB) {
		t.Errorf("cross-run list should target runB, got:\n%s", r.Content)
	}

	// session_summary honors run_id (reads B's task).
	sum := SessionSummary(deps)
	if r := sum.ParseAndExecute(ctx, `{"session_id":"s1","run_id":"`+runB+`"}`); r.IsError || !strings.Contains(r.Content, "build the thing") {
		t.Errorf("cross-run summary failed: %+v", r)
	}
}

// mkStepPtr returns a pointer to n (observation step key helper).
func mkStepPtr(n int) *int { return &n }

// seedOpenPhaseSession builds a session with a closed phase over steps 1-3 and
// open activity in steps 4-8, exercising tool calls, an external message, and a
// mix of summarized / unsummarized steps.
func seedOpenPhaseSession(t *testing.T, s db.Store) (string, string) {
	t.Helper()
	ctx := context.Background()
	runID := db.NewRunID()
	must(t, s.CreateRun(ctx, db.RunRecord{RunID: runID, CreatedAt: time.Now().UTC()}))
	must(t, s.CreateSession(ctx, db.SessionRecord{RunID: runID, SessionID: "s1", Status: db.SessionOngoing, CreatedAt: time.Now().UTC()}))

	must(t, appended(s.AppendEvent(ctx, runID, "s1", &event.SystemEvent{Content: "SYS", Marker: event.MarkerSystemPrompt})))
	must(t, appended(s.AppendEvent(ctx, runID, "s1", &event.UserEvent{Content: "TASK: do work"})))

	adv := func() { _, err := s.AdvanceStep(ctx, runID, "s1"); must(t, err) }
	append2 := func(step int, e event.Event) {
		must(t, s.AppendEventAtStep(ctx, runID, "s1", step, e))
	}

	// steps 1-3: closed phase (plain assistant turns).
	for _, c := range []string{"phase-a1", "phase-a2", "phase-a3"} {
		adv()
		must(t, appended(s.AppendEvent(ctx, runID, "s1", &event.AssistantEvent{Content: c})))
	}
	// step 4: assistant with a bash tool call + its (omitted) result.
	adv()
	append2(4, &event.AssistantEvent{
		Content:   "exploring the tree",
		ToolCalls: []event.ToolCall{{ID: "t1", Name: "bash", Arguments: `{"command":"grep -n needle file.go"}`}},
	})
	append2(4, &event.ToolResultEvent{ToolCallID: "t1", Content: "RESULT_BODY_SHOULD_BE_OMITTED"})
	// step 5: assistant with a view_file tool call.
	adv()
	append2(5, &event.AssistantEvent{
		ToolCalls: []event.ToolCall{{ID: "t2", Name: "view_file", Arguments: `{"path":"internal/foo/bar.go"}`}},
	})
	// step 6: an inbound environment message (external input).
	adv()
	append2(6, &event.MessageEvent{Content: "job done xid=123", Sender: "watcher", SenderType: event.SenderTypeEnvironment})
	// steps 7-8: plain assistant turns.
	for _, c := range []string{"more-work-7", "final-8"} {
		adv()
		append2(stepOf(t, s, runID), &event.AssistantEvent{Content: c})
	}

	// Closed phase over steps 1-3.
	must(t, s.AppendObservation(ctx, db.ObservationRecord{
		ObsID: "ph-1-3", RunID: runID, Kind: "phase_summary", SessionID: "s1", Step: mkStepPtr(3),
		Data:      map[string]any{"title": "Setup", "summary": "closed phase work", "start_step": 1, "end_step": 3},
		CreatedAt: time.Now().UTC(),
	}))
	// Step summaries for steps 4 and 5 (6-8 intentionally unsummarized).
	must(t, s.AppendObservation(ctx, db.ObservationRecord{
		ObsID: "st-4", RunID: runID, Kind: "step_summary", SessionID: "s1", Step: mkStepPtr(4),
		Data:      map[string]any{"summary": "searched for needle"},
		CreatedAt: time.Now().UTC(),
	}))
	must(t, s.AppendObservation(ctx, db.ObservationRecord{
		ObsID: "st-5", RunID: runID, Kind: "step_summary", SessionID: "s1", Step: mkStepPtr(5),
		Data:      map[string]any{"summary": "opened bar.go"},
		CreatedAt: time.Now().UTC(),
	}))
	must(t, s.SetLastSummarizedStep(ctx, runID, "s1", 5))
	must(t, s.SetLastPhasedStep(ctx, runID, "s1", 3))
	return runID, "s1"
}

// stepOf returns the session's current step (for appending at the just-advanced step).
func stepOf(t *testing.T, s db.Store, runID string) int {
	t.Helper()
	sess, err := s.GetSession(context.Background(), runID, "s1")
	must(t, err)
	return sess.CurrentStep
}

func TestFormatOpenPhase_DisplayModes(t *testing.T) {
	s := openMem(t)
	runID, sid := seedOpenPhaseSession(t, s)

	// tailN=2: only steps 7,8 are "recent". Step 4 & 5 are summarized and NOT
	// recent → header only; step 6 has an external input → body forced.
	block, openLo, err := FormatOpenPhase(context.Background(), s, runID, sid, -1, 2)
	if err != nil {
		t.Fatal(err)
	}
	if openLo != 3 {
		t.Errorf("openLo = %d, want 3 (last closed phase end)", openLo)
	}

	// Closed-phase steps are excluded entirely.
	if strings.Contains(block, "phase-a2") || strings.Contains(block, "step 3:") {
		t.Errorf("closed-phase content leaked into open phase\n---\n%s", block)
	}
	// Summarized headers present for all open steps.
	for _, want := range []string{"step 4: searched for needle", "step 5: opened bar.go", "step 6:", "step 7:", "step 8:"} {
		if !strings.Contains(block, want) {
			t.Errorf("missing header %q\n---\n%s", want, block)
		}
	}
	// Step 4 is summarized and not within the last 2 → header only, no body.
	if strings.Contains(block, "exploring the tree") {
		t.Errorf("non-recent summarized step should not show its body\n---\n%s", block)
	}
	// Tool RESULT bodies are always omitted.
	if strings.Contains(block, "RESULT_BODY_SHOULD_BE_OMITTED") {
		t.Errorf("tool result body must be omitted\n---\n%s", block)
	}
	// Step 6 carries an external input → body forced, message shown in full.
	if !strings.Contains(block, "job done xid=123") {
		t.Errorf("step with external input should show its body\n---\n%s", block)
	}
	// Recent step 7/8 (within tailN) show their assistant body.
	if !strings.Contains(block, "more-work-7") || !strings.Contains(block, "final-8") {
		t.Errorf("recent steps should show their body\n---\n%s", block)
	}
}

func TestFormatOpenPhase_ToolCallBriefs(t *testing.T) {
	s := openMem(t)
	runID, sid := seedOpenPhaseSession(t, s)

	// Large tailN so step 4's body (with the bash tool call) renders.
	block, _, err := FormatOpenPhase(context.Background(), s, runID, sid, -1, 100)
	if err != nil {
		t.Fatal(err)
	}
	// bash → verb/target brief; view_file → "view_file bar.go".
	if !strings.Contains(block, "· search needle") {
		t.Errorf("bash tool call should render as a verb/target brief\n---\n%s", block)
	}
	if !strings.Contains(block, "· view_file bar.go") {
		t.Errorf("view_file tool call should render as a one-line brief\n---\n%s", block)
	}
	// The raw JSON arguments must not leak.
	if strings.Contains(block, "\"command\"") || strings.Contains(block, "internal/foo/bar.go") {
		t.Errorf("raw tool-call arguments leaked\n---\n%s", block)
	}
}

func TestFormatOpenPhase_ForceReopenWhenAllPhased(t *testing.T) {
	ctx := context.Background()
	s := openMem(t)
	runID, sid := seedOpenPhaseSession(t, s)

	// Close a SECOND phase over steps 4-8, so everything is phased.
	must(t, s.AppendObservation(ctx, db.ObservationRecord{
		ObsID: "ph-4-8", RunID: runID, Kind: "phase_summary", SessionID: "s1", Step: mkStepPtr(8),
		Data:      map[string]any{"title": "Investigation", "summary": "second phase", "start_step": 4, "end_step": 8},
		CreatedAt: time.Now().UTC(),
	}))
	must(t, s.SetLastPhasedStep(ctx, runID, sid, 8))

	// With all steps phased, the LAST phase (4-8) is force-reopened.
	block, openLo, err := FormatOpenPhase(ctx, s, runID, sid, -1, 2)
	if err != nil {
		t.Fatal(err)
	}
	if openLo != 3 {
		t.Errorf("openLo = %d, want 3 (reopen last phase 4-8)", openLo)
	}
	if !strings.Contains(block, "step 4:") || !strings.Contains(block, "step 8:") {
		t.Errorf("reopened phase should render its steps 4-8\n---\n%s", block)
	}
}

// A failed-summarization sentinel is not shown as the header; the step is
// expanded to its raw body instead.
func TestFormatOpenPhase_FailedSummarizationExpands(t *testing.T) {
	ctx := context.Background()
	s := openMem(t)
	runID, sid := seedOpenPhaseSession(t, s)

	// Overwrite step 4's summary with the failure sentinel.
	must(t, s.AppendObservation(ctx, db.ObservationRecord{
		ObsID: "st-4-fail", RunID: runID, Kind: "step_summary", SessionID: sid, Step: mkStepPtr(4),
		Data:      map[string]any{"summary": db.SummarizationFailedPrefix + " LLM call failed: boom"},
		CreatedAt: time.Now().UTC(),
	}))

	// tailN=1 so step 4 is neither recent nor input-bearing: only the failure
	// marker could force expansion.
	block, _, err := FormatOpenPhase(ctx, s, runID, sid, -1, 1)
	if err != nil {
		t.Fatal(err)
	}
	// The failure sentinel must NOT appear as a header.
	if strings.Contains(block, db.SummarizationFailedPrefix) {
		t.Errorf("failed-summarization sentinel should not be shown\n---\n%s", block)
	}
	// Instead, step 4's raw body is expanded.
	if !strings.Contains(block, "exploring the tree") || !strings.Contains(block, "· search needle") {
		t.Errorf("failed-summarization step should be expanded to its body\n---\n%s", block)
	}
}

// A no-tool-call assistant reply (operator-facing summary) is always expanded,
// even when summarized and not recent.
func TestFormatOpenPhase_NoToolAssistantExpands(t *testing.T) {
	ctx := context.Background()
	s := openMem(t)
	runID := db.NewRunID()
	must(t, s.CreateRun(ctx, db.RunRecord{RunID: runID, CreatedAt: time.Now().UTC()}))
	must(t, s.CreateSession(ctx, db.SessionRecord{RunID: runID, SessionID: "s1", Status: db.SessionOngoing, CreatedAt: time.Now().UTC()}))
	must(t, appended(s.AppendEvent(ctx, runID, "s1", &event.UserEvent{Content: "TASK: x"})))
	// step 1: a no-tool-call assistant reply (a summary to the operator).
	_, err := s.AdvanceStep(ctx, runID, "s1")
	must(t, err)
	must(t, appended(s.AppendEvent(ctx, runID, "s1", &event.AssistantEvent{Content: "Here is my summary of the work: I did X and Y."})))
	// steps 2-3: plain tool-using turns to push step 1 out of the recent window.
	for i := 0; i < 2; i++ {
		_, err := s.AdvanceStep(ctx, runID, "s1")
		must(t, err)
		must(t, s.AppendEventAtStep(ctx, runID, "s1", stepOf(t, s, runID), &event.AssistantEvent{
			ToolCalls: []event.ToolCall{{ID: "x", Name: "bash", Arguments: `{"command":"ls"}`}},
		}))
	}
	// Summarize step 1 (so it is NOT expanded by the no-summary rule).
	must(t, s.AppendObservation(ctx, db.ObservationRecord{
		ObsID: "st-1", RunID: runID, Kind: "step_summary", SessionID: "s1", Step: mkStepPtr(1),
		Data:      map[string]any{"summary": "replied to operator"},
		CreatedAt: time.Now().UTC(),
	}))
	must(t, s.SetLastSummarizedStep(ctx, runID, "s1", 1))

	// tailN=1 so step 1 is not recent; only the no-tool-call rule forces it open.
	block, _, err := FormatOpenPhase(ctx, s, runID, "s1", -1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(block, "step 1: replied to operator") {
		t.Errorf("summarized step should keep its header\n---\n%s", block)
	}
	if !strings.Contains(block, "Here is my summary of the work") {
		t.Errorf("no-tool-call assistant reply should be expanded verbatim\n---\n%s", block)
	}
}

// A conclude call's result is the session's result: rendered in full, like
// a reply without tool calls, and its step is shown even when summarized.
// conclude() without a result is a one-line brief.
func TestRenderStepBody_ConcludeResult(t *testing.T) {
	result := strings.Repeat("All 12 tests pass after the fix. ", 10)
	recs := []db.EventRecord{{Event: &event.AssistantEvent{ToolCalls: []event.ToolCall{
		{ID: "c1", Name: event.ConcludeTool, Arguments: `{"result":"` + result + `"}`}}}}}
	var b strings.Builder
	renderStepBody(&b, recs)
	if !strings.Contains(b.String(), "conclude") || !strings.Contains(b.String(), strings.TrimSpace(result)) {
		t.Errorf("the result isn't rendered in full:\n%s", b.String())
	}
	if !expandStep(recs, 5, 20, 1, true) {
		t.Error("a summarized step with a conclude result is not expanded")
	}
	waiting := []db.EventRecord{{Event: &event.AssistantEvent{ToolCalls: []event.ToolCall{
		{ID: "c2", Name: event.ConcludeTool, Arguments: `{}`}}}}}
	b.Reset()
	renderStepBody(&b, waiting)
	if strings.TrimSpace(b.String()) != "· conclude" || expandStep(waiting, 5, 20, 1, true) {
		t.Errorf("conclude() renders as %q (expanded %v), want a brief, not expanded", b.String(), expandStep(waiting, 5, 20, 1, true))
	}
}

// A conclude call made alongside other calls failed on its own (it is
// exclusive): it reads as a brief, not as a conclusion, and doesn't expand
// its step.
func TestRenderStepBody_ConcludeAmongOtherCalls(t *testing.T) {
	recs := []db.EventRecord{{Event: &event.AssistantEvent{ToolCalls: []event.ToolCall{
		{ID: "b1", Name: "bash", Arguments: `{"command":"make test"}`},
		{ID: "c1", Name: event.ConcludeTool, Arguments: `{"result":"All tests pass."}`}}}}}
	var b strings.Builder
	renderStepBody(&b, recs)
	if strings.Contains(b.String(), "All tests pass.") || !strings.Contains(b.String(), "· conclude") {
		t.Errorf("a failed conclude renders as:\n%s\nwant a brief, not the result", b.String())
	}
	if expandStep(recs, 5, 20, 1, true) {
		t.Error("a failed conclude expands its step")
	}
}

// Another agent reading this session's steps (a verifier, a parent) sees a
// conclusion-check nudge as amplio's, not as the operator's words.
func TestRenderStepBody_HarnessNudgeLabel(t *testing.T) {
	var b strings.Builder
	renderStepBody(&b, []db.EventRecord{
		{Event: &event.UserEvent{Content: "please also check X"}},
		{Event: &event.UserEvent{Content: "[system] Before you conclude, these are still running:", Check: event.CheckLeftovers}},
	})
	out := b.String()
	if !strings.Contains(out, "user") || !strings.Contains(out, "amplio") {
		t.Errorf("want the operator's message labelled user and the nudge labelled amplio:\n%s", out)
	}
	if strings.Count(out, "user") != 1 {
		t.Errorf("the nudge is labelled as the operator's:\n%s", out)
	}
}

// Another agent inspecting a session sees nothing of a newer binary's events:
// not in session_steps, session_peek or session_summary, and no step header for
// a step that holds only such an event.
func TestInspect_SkipsUnknownEvents(t *testing.T) {
	s := openMem(t)
	ctx := context.Background()
	runID, sid := seedSession(t, s)
	_, err := s.AdvanceStep(ctx, runID, sid) // step 6: only the newer event
	must(t, err)
	must(t, appended(s.AppendEvent(ctx, runID, sid,
		&event.UnknownEvent{Type: "teleport", Raw: []byte(`{"type":"teleport","criteria":"VERIFY-CRITERIA"}`)})))
	deps := &Deps{Store: s, RunID: runID}

	for name, out := range map[string]string{
		"session_steps":      SessionSteps(deps).ParseAndExecute(ctx, `{"session_id":"s1"}`).Content,
		"session_steps full": SessionSteps(deps).ParseAndExecute(ctx, `{"session_id":"s1","full":true}`).Content,
		"session_steps page": SessionSteps(deps).ParseAndExecute(ctx, `{"session_id":"s1","full":true,"start_step":0,"end_step":6,"cursor":"start"}`).Content,
		"session_peek":       SessionPeek(deps).ParseAndExecute(ctx, `{"session_id":"s1","last_n_steps":3}`).Content,
		"session_summary":    SessionSummary(deps).ParseAndExecute(ctx, `{"session_id":"s1"}`).Content,
	} {
		if !strings.Contains(out, "raw tail message") {
			t.Errorf("%s lost the session's own events:\n%s", name, out)
		}
		if strings.Contains(out, "teleport") || strings.Contains(out, "unknown") || strings.Contains(out, "step 6") {
			t.Errorf("%s shows the newer event:\n%s", name, out)
		}
	}
}

// A change to a session's verification, and the harness's steps in it, read
// as one line each; a step holding one is shown even when summarized.
func TestRenderStepBody_Verify(t *testing.T) {
	var b strings.Builder
	recs := []db.EventRecord{
		{Event: &event.VerifyEvent{Action: event.VerifySet, By: "boss", Criteria: "tests pass", MaxRounds: 3}},
		{Event: &event.VerifyEvent{Action: event.VerifyRejected, By: event.ByHarness, Verifier: "quick-rabbit", Round: 1}},
		{Event: event.VerifierOutcome("quick-rabbit", "FAIL\n\nno unit", "", time.Time{})},
		{Event: event.VerifierOutcome("quick-rabbit", "llm call: 404", db.SessionCrashed, time.Time{})},
		{Event: &event.VerifyEvent{Action: event.VerifyClear, By: "operator"}},
		{Event: &event.VerifyEvent{Action: event.VerifyWithdrawn, By: event.ByHarness, Verifier: "quick-rabbit", Round: 2,
			Reason: "verification was turned off, which withdrew v1, candidate 2"}},
		{Event: &event.VerifyEvent{Action: event.VerifyStale, By: event.ByHarness, Verifier: "quick-rabbit",
			Outcome: &event.VerifyOutcome{Verifier: "quick-rabbit", Verdict: event.VerdictPass},
			Reason:  "for v1, candidate 2, withdrawn when verification was turned off"}},
	}
	renderStepBody(&b, recs)
	for _, want := range []string{
		"[verify] set by boss, against: tests pass",
		"[verify] rejected · verifier quick-rabbit · round 1",
		"[verify] verdict FAIL from verifier quick-rabbit\n    no unit",
		"[verify] verifier quick-rabbit stopped without a verdict: crashed\n    llm call: 404",
		"[verify] cleared by operator",
		"[verify] withdrawn: verification was turned off, which withdrew v1, candidate 2 · verifier quick-rabbit · round 2",
		"[verify] stale verdict PASS from verifier quick-rabbit, ignored: for v1, candidate 2, withdrawn when verification was turned off",
	} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("render lacks %q:\n%s", want, b.String())
		}
	}
	if !expandStep(recs[4:], 5, 20, 1, true) || !expandStep(recs[2:3], 5, 20, 1, true) {
		t.Error("a summarized step with a verification change or a verdict is not expanded")
	}
}

// A loop's tick reads as its loop's, and the loop's changes are shown, who
// made them and the schedule in words, without the prompt: in a summary or a
// compaction an agent reads, it would pass for a request.
func TestRenderStepBody_Loops(t *testing.T) {
	sched := &event.Schedule{Kind: event.ScheduleRRule, Spec: "DTSTART:20261110T120000Z\nRRULE:FREQ=MINUTELY;COUNT=3"}
	var b strings.Builder
	renderStepBody(&b, []db.EventRecord{
		{Event: &event.LoopEvent{Action: event.LoopSet, ID: "1", Prompt: "report the eval", By: event.ByOperator,
			Schedule: sched, Summary: "every 1m, 3 times"}},
		{Event: &event.UserEvent{Content: "[loop 1 · every 1m, 3 times · tick 1] report the eval", Loop: &event.LoopTick{ID: "1", N: 1}}},
		{Event: &event.LoopEvent{Action: event.LoopEdit, ID: "1", Prompt: "report the eval", By: event.ByOperator,
			Schedule: sched, Verify: &event.LoopVerify{MaxRounds: 2}}},
		{Event: &event.UserEvent{Content: "[loop 1 · every 1m, 3 times · tick 2 · verification v1] report the eval",
			Loop: &event.LoopTick{ID: "1", N: 2, Version: 1}}},
		{Event: &event.LoopEvent{Action: event.LoopStop, ID: "1", By: event.ByOperator}},
		{Event: &event.LoopEvent{Action: event.LoopEnded, ID: "1", By: event.ByHarness, Reason: "run archived"}},
	})
	want := `    [loop 1 set by the operator] schedule: every 1m, 3 times
    [loop 1] [loop 1 · every 1m, 3 times · tick 1] report the eval
    [loop 1 changed by the operator] schedule: DTSTART:20261110T120000Z RRULE:FREQ=MINUTELY;COUNT=3
    verify each tick: up to 2 rounds
    [loop 1, verification v1] [loop 1 · every 1m, 3 times · tick 2 · verification v1] report the eval
    [loop 1 stopped by the operator]
    [loop 1 ended by amplio] run archived
`
	if got := b.String(); got != want {
		t.Errorf("render:\n%s\nwant:\n%s", got, want)
	}
}

// seedSteps creates session s1 in a new run holding steps[i] at step i.
func seedSteps(t *testing.T, s db.Store, steps ...[]event.Event) string {
	t.Helper()
	ctx := t.Context()
	runID := db.NewRunID()
	must(t, s.CreateRun(ctx, db.RunRecord{RunID: runID, CreatedAt: time.Now().UTC()}))
	must(t, s.CreateSession(ctx, db.SessionRecord{RunID: runID, SessionID: "s1", Status: db.SessionOngoing, CreatedAt: time.Now().UTC()}))
	for step, evs := range steps {
		if step > 0 {
			_, err := s.AdvanceStep(ctx, runID, "s1")
			must(t, err)
		}
		for _, e := range evs {
			must(t, s.AppendEventAtStep(ctx, runID, "s1", step, e))
		}
	}
	return runID
}

// big is an assistant event whose content starts with "<tag>-BEGIN", ends with
// "<tag>-END" and is n characters long in between.
func big(tag string, n int) *event.AssistantEvent {
	return &event.AssistantEvent{Content: tag + "-BEGIN\n" + strings.Repeat("x", n) + "\n" + tag + "-END"}
}

func small(content string) *event.AssistantEvent { return &event.AssistantEvent{Content: content} }

// steps runs session_steps on s1 with the given extra args.
func steps(t *testing.T, s db.Store, runID, extra string) string {
	t.Helper()
	r := SessionSteps(&Deps{Store: s, RunID: runID}).ParseAndExecute(t.Context(), `{"session_id":"s1"`+extra+`}`)
	if r.IsError {
		t.Fatalf("session_steps%s: %s", extra, r.Content)
	}
	return r.Content
}

// overBudget reports a full-mode result longer than fullStepsBudget.
func overBudget(out string) error {
	if n := utf8.RuneCountInString(out); n > fullStepsBudget {
		return fmt.Errorf("the result is %d characters, over the %d budget", n, fullStepsBudget)
	}
	return nil
}

var continueRE = regexp.MustCompile(`Continue with start_step=(\d+)`)

// continueStep is the start_step a session_steps note says to continue
// from, or -1 if there is none.
func continueStep(t *testing.T, out string) int {
	t.Helper()
	m := continueRE.FindAllStringSubmatch(out, -1)
	if len(m) == 0 {
		return -1
	}
	if len(m) > 1 {
		t.Fatalf("more than one continuation note:\n%s", out)
	}
	n, err := strconv.Atoi(m[0][1])
	must(t, err)
	return n
}

// The compact view cuts a long event to one short line; full mode shows it
// whole, line breaks kept, under a header naming its step and type.
func TestSessionSteps_FullShowsWholeEvent(t *testing.T) {
	s := openMem(t)
	long := big("LONG", 500)
	runID := seedSteps(t, s, []event.Event{&event.UserEvent{Content: "TASK"}}, []event.Event{long})

	if out := steps(t, s, runID, ``); strings.Contains(out, "LONG-END") || !strings.Contains(out, "LONG-BEGIN") {
		t.Errorf("the compact view should cut the long event short:\n%s", out)
	}
	out := steps(t, s, runID, `,"full":true`)
	if err := overBudget(out); err != nil {
		t.Error(err)
	}
	if !strings.Contains(out, "--- step 1 · assistant ---\n"+long.ToText()+"\n") {
		t.Errorf("full mode should show the event whole under its header:\n%s", out)
	}
	if !strings.Contains(out, "--- step 0 · user ---") || strings.Contains(out, "[Stopped") || strings.Contains(out, "[Cut") {
		t.Errorf("full mode should show every event and no note:\n%s", out)
	}
}

func TestSessionSteps_PagesWithinStep(t *testing.T) {
	s := openMem(t)
	// Page one ends inside a multibyte result. Page two ends exactly at
	// its final newline. Page three must start at the next result.
	call := small("CALL")
	large := &event.ToolResultEvent{ToolCallID: "t1", Content: strings.Repeat("a界🦊\n", 15000)}
	first := "\n--- step 1 · assistant ---\n" + call.ToText() + "\n\n--- step 1 · tool_result ---\n"
	padding := 2*fullStepsPageBody - utf8.RuneCountInString(first+large.ToText()+"\n")
	large.Content += strings.Repeat("界", padding)
	result := &event.ToolResultEvent{ToolCallID: "t2", Content: "RESULT"}
	next := small("NEXT")
	runID := seedSteps(t, s, nil, []event.Event{call, large, result}, []event.Event{next})
	want := first + large.ToText() + "\n\n--- step 1 · tool_result ---\n" + result.ToText() +
		"\n\n--- step 2 · assistant ---\n" + next.ToText() + "\n"

	var got strings.Builder
	cursor := "start"
	for page := 1; cursor != "end"; page++ {
		if page > 3 {
			t.Fatal("expected three pages")
		}
		args := fmt.Sprintf(`,"start_step":1,"end_step":2,"full":true,"cursor":%q`, cursor)
		out := steps(t, s, runID, args)
		if err := overBudget(out); err != nil {
			t.Error(err)
		}
		head, body, ok := strings.Cut(out, "\n")
		if !ok || !strings.HasPrefix(head, "next=") || !utf8.ValidString(body) || body == "" {
			t.Fatalf("invalid page %d", page)
		}
		if page == 3 && !strings.HasPrefix(body, "\n--- step 1 · tool_result ---\n") {
			t.Error("expected the next tool result at the page boundary")
		}
		got.WriteString(body)
		cursor = strings.TrimPrefix(head, "next=")
		if page == 1 {
			// Newer inputs must neither invalidate the cursor nor appear on later pages.
			must(t, s.AppendEventAtStep(t.Context(), runID, "s1", 3, small("FRESH")))
		}
	}
	if got.String() != want {
		t.Error("joined pages differ from the complete events in steps 1-2")
	}
}

func TestSessionStepsThrough_OtherSessions(t *testing.T) {
	ctx := t.Context()
	s := openMem(t)
	runID := seedSteps(t, s, []event.Event{small("CURRENT")})
	other := seedSteps(t, s, nil, []event.Event{small("OTHER RUN")})
	must(t, s.CreateSession(ctx, db.SessionRecord{RunID: runID, SessionID: "s2", Status: db.SessionOngoing, CreatedAt: time.Now().UTC()}))
	must(t, s.AppendEventAtStep(ctx, runID, "s2", 1, small("OTHER SESSION")))

	read := SessionStepsThrough(&Deps{Store: s, RunID: runID}, "s1", 0)
	for args, want := range map[string]string{
		`{"session_id":"s2"}`: "OTHER SESSION",
		fmt.Sprintf(`{"session_id":"s1","run_id":%q}`, other): "OTHER RUN",
	} {
		if got := read.ParseAndExecute(ctx, args); got.IsError || !strings.Contains(got.Content, want) {
			t.Errorf("expected %q outside the compacted session, got %q", want, got.Content)
		}
	}
}

func TestSessionSteps_RejectsInvalidCursor(t *testing.T) {
	s := openMem(t)
	runID := seedSteps(t, s, []event.Event{big("LARGE", 40000)})
	const args = `,"start_step":0,"end_step":0,"full":true`
	out := steps(t, s, runID, args+`,"cursor":"start"`)
	head, _, _ := strings.Cut(out, "\n")
	cursor := strings.TrimPrefix(head, "next=")
	if cursor == "end" || cursor == head {
		t.Fatalf("expected a continuation, got %q", head)
	}

	reject := func(extra, token string) {
		t.Helper()
		input := fmt.Sprintf(`{"session_id":"s1"%s,"cursor":%q}`, extra, token)
		r := SessionSteps(&Deps{Store: s, RunID: runID}).ParseAndExecute(t.Context(), input)
		if !r.IsError {
			t.Errorf("accepted %s", input)
		}
	}
	reject(`,"start_step":0,"end_step":0`, "start")
	reject(`,"start_step":0,"full":true`, "start")
	reject(`,"end_step":0,"full":true`, "start")
	reject(`,"start_step":-1,"end_step":0,"full":true`, "start")
	reject(`,"start_step":1,"end_step":0,"full":true`, "start")
	reject(`,"start_step":0,"end_step":1,"full":true`, cursor)
	for _, bad := range []string{"end", "-1.0.x", "0.-1.x", "999.0.x", cursor + "x"} {
		reject(args, bad)
	}
	// A late event, even at the same step, changes the range.
	must(t, s.AppendEventAtStep(t.Context(), runID, "s1", 0, small("LATE")))
	reject(args, cursor)
}

// Events that don't all fit stop before the first that doesn't, with a note
// to continue from its step, which then shows it whole.
func TestSessionSteps_FullStopsAtBudget(t *testing.T) {
	s := openMem(t)
	runID := seedSteps(t, s,
		[]event.Event{&event.UserEvent{Content: "TASK"}},
		[]event.Event{big("ONE", 20000)},
		[]event.Event{big("TWO", 20000)},
		[]event.Event{small("THREE")})

	out := steps(t, s, runID, `,"full":true`)
	if err := overBudget(out); err != nil {
		t.Error(err)
	}
	if !strings.Contains(out, "ONE-END") || strings.Contains(out, "TWO-BEGIN") || strings.Contains(out, "THREE") {
		t.Errorf("want step 1 whole and nothing from steps 2-3:\n%s", out)
	}
	note := fmt.Sprintf("\n[Stopped at the 32000-character limit before the next event (step 2, assistant, %d characters). Continue with start_step=2.]\n",
		utf8.RuneCountInString(big("TWO", 20000).ToText()))
	if !strings.HasSuffix(out, note) {
		t.Errorf("want a note to continue from step 2:\n%s", out)
	}
	out = steps(t, s, runID, `,"start_step":2,"full":true`)
	if !strings.Contains(out, "TWO-END") || !strings.Contains(out, "THREE") || continueStep(t, out) != -1 {
		t.Errorf("continuing should show steps 2-3 whole:\n%s", out)
	}
}

// An event too big to fit in the range's first step is cut, with a note
// giving its size, the events of its step left out, and the next step.
func TestSessionSteps_FullCutsFirstStep(t *testing.T) {
	s := openMem(t)
	huge := big("HUGE", 50000)
	runID := seedSteps(t, s,
		[]event.Event{&event.UserEvent{Content: "TASK"}},
		[]event.Event{huge, &event.ToolResultEvent{ToolCallID: "t1", Content: "RESULT"}},
		[]event.Event{small("NEXT")})

	out := steps(t, s, runID, `,"start_step":1,"full":true`)
	if err := overBudget(out); err != nil {
		t.Error(err)
	}
	hugeStart := strings.Contains(out, "--- step 1 · assistant ---\n==== assistant ====\nHUGE-BEGIN")
	pastIt := strings.Contains(out, "HUGE-END") || strings.Contains(out, "RESULT") || strings.Contains(out, "NEXT")
	if !hugeStart || pastIt {
		t.Errorf("want the start of the huge event and nothing after it:\n%s", out)
	}
	note := fmt.Sprintf("this event is %d characters", utf8.RuneCountInString(huge.ToText()))
	if !strings.Contains(out, note) || !strings.Contains(out, "1 later event of step 1 was left out.") || continueStep(t, out) != 2 {
		t.Errorf("want a note with %q, the event left out and start_step=2:\n%s", note, out)
	}
	// No later step in the range: nothing to continue with.
	out = steps(t, s, runID, `,"start_step":1,"end_step":1,"full":true`)
	if !strings.Contains(out, note) || continueStep(t, out) != -1 {
		t.Errorf("want the size note and no continuation:\n%s", out)
	}
}

// Following the notes from the start always moves on and reaches every
// event, including past a step that holds a small event then a huge one.
func TestSessionSteps_FullNotesMakeProgress(t *testing.T) {
	s := openMem(t)
	runID := seedSteps(t, s,
		[]event.Event{small("S0")},
		[]event.Event{small("S1A"), big("S1B", 50000)},
		[]event.Event{small("S2")},
		[]event.Event{big("S3", 40000)},
		[]event.Event{small("S4")})

	var all strings.Builder
	var starts []int
	for start := 0; start != -1 && len(starts) < 10; {
		starts = append(starts, start)
		out := steps(t, s, runID, fmt.Sprintf(`,"start_step":%d,"full":true`, start))
		if err := overBudget(out); err != nil {
			t.Error(err)
		}
		all.WriteString(out)
		next := continueStep(t, out)
		if next != -1 && next <= start {
			t.Fatalf("a note says to continue from step %d after starting at %d:\n%s", next, start, out)
		}
		start = next
	}
	if fmt.Sprint(starts) != "[0 1 2 3 4]" {
		t.Errorf("following the notes started at steps %v, want [0 1 2 3 4]", starts)
	}
	for _, want := range []string{"S0", "S1A", "S1B-BEGIN", "S2", "S3-BEGIN", "S4", "(it shows this step's events above again)"} {
		if !strings.Contains(all.String(), want) {
			t.Errorf("following the notes never showed %q:\n%s", want, all.String())
		}
	}
}

// An event cut in the range's first step shows less than it holds, ending in
// "…", at every size around the limit.
func TestSessionSteps_FullCutShowsLess(t *testing.T) {
	s := openMem(t)
	cuts, whole := 0, 0
	for n := fullStepsBudget - fullStepsNoteRoom - 120; n < fullStepsBudget-fullStepsNoteRoom; n++ {
		runID := seedSteps(t, s, []event.Event{small("TASK")}, []event.Event{small(strings.Repeat("x", n))})
		out := steps(t, s, runID, `,"start_step":1,"full":true`)
		if err := overBudget(out); err != nil {
			t.Errorf("content of %d: %v", n, err)
		}
		m := cutRE.FindStringSubmatch(out)
		if m == nil {
			whole++
			continue
		}
		cuts++
		size, _ := strconv.Atoi(m[1])
		shown, _ := strconv.Atoi(m[2])
		if shown >= size || !strings.Contains(out, "x…\n") {
			t.Errorf("content of %d: the cut shows %d of %d characters, or doesn't end in \"…\"", n, shown, size)
		}
	}
	if cuts == 0 || whole == 0 {
		t.Errorf("want sizes on both sides of the limit: %d cut, %d whole", cuts, whole)
	}
}

var cutRE = regexp.MustCompile(`this event is (\d+) characters and only the first (\d+) are shown`)

// Every cut in the inspection tools keeps multi-byte characters whole.
func TestInspect_CutsKeepUTF8(t *testing.T) {
	ctx := t.Context()
	s := openMem(t)
	// The odd "x" puts a cut by bytes inside a three-byte character.
	wide := func(n int) string { return "x" + strings.Repeat("世", n) }
	many := make([]event.Event, 80)
	for i := range many {
		many[i] = small(wide(600))
	}
	runID := seedSteps(t, s, []event.Event{&event.UserEvent{Content: wide(40000)}}, many)
	deps := &Deps{Store: s, RunID: runID}

	var body strings.Builder
	writeBody(&body, "user", wide(2500))
	summary, err := LayeredSummary(ctx, s, runID, "s1", -1)
	must(t, err)
	peek := SessionPeek(deps).ParseAndExecute(ctx, `{"session_id":"s1"}`).Content
	for name, out := range map[string]string{
		"session_steps":   SessionSteps(deps).ParseAndExecute(ctx, `{"session_id":"s1"}`).Content,
		"session_peek":    peek,
		"session_summary": summary,
		"writeBody":       body.String(),
		// Two title lengths, two characters apart: a cut by bytes lands inside a
		// character in at least one.
		"session_steps full":   SessionSteps(deps).ParseAndExecute(ctx, `{"session_id":"s1","end_step":0,"full":true}`).Content,
		"session_steps full 0": SessionSteps(deps).ParseAndExecute(ctx, `{"session_id":"s1","start_step":0,"end_step":0,"full":true}`).Content,
	} {
		if !utf8.ValidString(out) || !strings.Contains(out, "世…") {
			t.Errorf("%s isn't cut, or is cut inside a character:\n%s", name, util.TruncateRunes(out, 300))
		}
	}
	if !strings.HasSuffix(peek, "\n[...truncated...]") || utf8.RuneCountInString(peek) > peekBudget+20 {
		t.Errorf("session_peek isn't cut to its budget: %d characters", utf8.RuneCountInString(peek))
	}
}
