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

// Package inspect provides tools for inspecting sessions and events.
package inspect

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"amplio/internal/db"
	"amplio/internal/event"
	"amplio/internal/tool"
	"amplio/internal/toolsummary"
	"amplio/internal/util"
)

// Deps holds the dependencies needed by inspection tools.
type Deps struct {
	Store db.Store
	RunID string
}

// run returns the run to inspect: the override (a cross-run target supplied via
// the tool's optional run_id arg) when non-empty, else the current run.
func (d *Deps) run(override string) string {
	if override != "" {
		return override
	}
	return d.RunID
}

// Observation kinds mirrored from the observer.
const (
	phaseSummaryKind = "phase_summary"
	stepSummaryKind  = "step_summary"
)

// --- session_list ---

// sessionInactiveWindow bounds how long a finished (terminal) session counts as
// "active" after its last status change. Live sessions (ongoing/awaiting) are
// always active regardless of age; this only governs how long
// concluded/crashed/cancelled ones stay rendered in full. Long (1h) because
// session_list is an on-demand orientation tool, not a per-turn feed.
const sessionInactiveWindow = time.Hour

type sessionListParams struct {
	RunID string `json:"run_id,omitempty" jsonschema_description:"Optional: a prior run's id to list sessions for instead of the current run."`
}

// sessionActive reports whether a session is "active": live (ongoing/awaiting)
// regardless of age, or terminal but having changed status within
// sessionInactiveWindow. Liveness is judged by STATUS, not timestamp, so a
// long-running agent (still ongoing) never counts as old.
func sessionActive(s db.SessionRecord, now time.Time) bool {
	if !db.SessionTerminalStatuses[s.Status] {
		return true // ongoing / awaiting / idle: live
	}
	return now.Sub(s.StatusChangedAt) <= sessionInactiveWindow
}

func SessionList(deps *Deps) *tool.Tool {
	return &tool.Tool{
		Name: "session_list",
		Description: "List sessions in a run (the current run, or a prior run via run_id) as an " +
			"indented tree (parent → children, children in spawn order). Active sessions show " +
			"full detail (status, agent type, step, task); long-finished ones are condensed to a " +
			"one-line [inactive] summary. Use session_summary for what a finished session did.",
		ParamType: &sessionListParams{},
		Execute: func(ctx context.Context, args json.RawMessage) (*tool.Result, error) {
			params, errResult := tool.ParseArgs[sessionListParams](args)
			if errResult != nil {
				return errResult, nil
			}
			runID := deps.run(params.RunID)
			sessions, err := deps.Store.ListSessions(ctx, runID)
			if err != nil {
				return &tool.Result{Content: fmt.Sprintf("Error: %s", err), IsError: true}, nil
			}
			if len(sessions) == 0 {
				return &tool.Result{Content: fmt.Sprintf("No sessions in run %s.", runID)}, nil
			}
			return &tool.Result{Content: renderSessionTree(runID, sessions, time.Now())}, nil
		},
	}
}

// renderSessionTree formats sessions as an indented tree. ListSessions returns
// rows ordered by created_at ASC, so children appear in spawn order under each
// parent. EVERY session is shown (so the agent never loses track of a spawned
// child, including crashed ones), but a long-finished session is condensed to a
// single [inactive] line with the task omitted — drill in with session_summary
// for details.
func renderSessionTree(runID string, sessions []db.SessionRecord, now time.Time) string {
	byID := make(map[string]db.SessionRecord, len(sessions))
	for _, s := range sessions {
		byID[s.SessionID] = s
	}
	// Second pass (sessions stay in created_at order): a session is a child if its
	// parent is present in this set, else a root (top-level, or parent out of set).
	children := make(map[string][]string) // parentID -> child session ids (created_at order)
	var roots []string
	for _, s := range sessions {
		if _, ok := byID[s.ParentID]; s.ParentID != "" && ok {
			children[s.ParentID] = append(children[s.ParentID], s.SessionID)
		} else {
			roots = append(roots, s.SessionID)
		}
	}

	var b strings.Builder
	fmt.Fprintf(&b, "Sessions in run %s:\n", runID)
	var walk func(id string, depth int)
	walk = func(id string, depth int) {
		s := byID[id]
		indent := strings.Repeat("  ", depth+1)
		if sessionActive(s, now) {
			fmt.Fprintf(&b, "%s%s: agent=%s status=%s step=%d created=%s status_changed=%s\n",
				indent, s.SessionID, s.AgentType, s.Status, s.CurrentStep,
				util.FormatLocalISO(s.CreatedAt), util.FormatLocalISO(s.StatusChangedAt))
			if s.Task != "" {
				fmt.Fprintf(&b, "%s  task=%q\n", indent, util.TruncateRunes(s.Task, 80))
			}
		} else {
			// Condensed: keep identity + status + when it ended so the tree stays
			// complete and crashed children stay visible; omit the task (the
			// longest field) — session_summary is the drill-in.
			fmt.Fprintf(&b, "%s%s: agent=%s status=%s step=%d status_changed=%s [inactive]\n",
				indent, s.SessionID, s.AgentType, s.Status, s.CurrentStep,
				util.FormatLocalISO(s.StatusChangedAt))
		}
		for _, c := range children[id] {
			walk(c, depth+1)
		}
	}
	for _, r := range roots {
		walk(r, 0)
	}
	return b.String()
}

// --- session_summary ---

type sessionSummaryParams struct {
	SessionID string `json:"session_id" jsonschema:"required" jsonschema_description:"Session ID to summarize"`
	RunID     string `json:"run_id,omitempty" jsonschema_description:"Optional: a prior run's id to inspect instead of the current run."`
}

// SessionSummary returns a compact, layered view of what a session did: closed
// phase summaries, then per-step summaries for the steps after the last closed
// phase, then the raw tail of not-yet-summarized events. The fastest way to
// understand a session without reading all its raw events.
func SessionSummary(deps *Deps) *tool.Tool {
	return &tool.Tool{
		Name:        "session_summary",
		Description: "View a compact layered summary of a session: closed phase summaries, recent per-step summaries, and the raw latest events. Use this before drilling into raw steps.",
		ParamType:   &sessionSummaryParams{},
		Execute: func(ctx context.Context, args json.RawMessage) (*tool.Result, error) {
			params, errResult := tool.ParseArgs[sessionSummaryParams](args)
			if errResult != nil {
				return errResult, nil
			}
			out, err := LayeredSummary(ctx, deps.Store, deps.run(params.RunID), params.SessionID, -1)
			if err != nil {
				return &tool.Result{Content: fmt.Sprintf("Error: %s", err), IsError: true}, nil
			}
			if strings.TrimSpace(out) == "" {
				return &tool.Result{Content: fmt.Sprintf("No summary yet for session %s (it may be too new; use session_steps for raw events).", params.SessionID)}, nil
			}
			return &tool.Result{Content: fmt.Sprintf("Summary of session %s:\n\n%s", params.SessionID, out)}, nil
		},
	}
}

// LayeredSummary renders a compact, bounded, layered view of a session's work
// through throughStep (use a negative throughStep for the whole session): an
// optional prior-compaction anchor, closed phase summaries, per-step summaries
// for steps after the last closed phase, and the raw tail of not-yet-summarized
// events. It is the curated context shared by the session_summary tool and by
// context compaction — keeping a summarizer's input small even when the raw
// event stream is too large to fit.
func LayeredSummary(ctx context.Context, store db.Store, runID, sessionID string, throughStep int) (string, error) {
	sess, err := store.GetSession(ctx, runID, sessionID)
	if err != nil {
		return "", err
	}
	if throughStep < 0 {
		throughStep = sess.CurrentStep
	}

	// Scan current-context events <= throughStep to anchor on the task and the
	// most recent prior compaction summary. Cheap: in-memory string work, not an
	// LLM call — only the rendered (compressed) portions below cost tokens.
	events, err := store.GetEvents(ctx, runID, sessionID, db.EventFilter{
		CurrentContextOnly: true, EndStep: &throughStep,
	})
	if err != nil {
		return "", err
	}
	task, priorSummary, priorStep := scanAnchors(events)

	var b strings.Builder
	if task != "" {
		fmt.Fprintf(&b, "TASK:\n%s\n\n", util.TruncateRunes(task, 2000))
	}
	if priorSummary != "" {
		fmt.Fprintf(&b, "EARLIER CONTEXT (already-summarized memory through step %d):\n%s\n\n", priorStep, priorSummary)
	}

	// Everything at or below the prior compaction is captured by priorSummary.
	floor := priorStep

	// Render the always-open final phase first — its lower bound (openLo) tells us
	// which phases are still CLOSED (end_step <= openLo) vs. folded into the open
	// phase (the force-reopened last one).
	openBlock, openLo, err := FormatOpenPhase(ctx, store, runID, sessionID, throughStep, 0)
	if err != nil {
		return "", err
	}

	// Closed phase summaries with floor < end_step <= openLo.
	phases, err := store.GetObservations(ctx, runID, db.ObsFilter{Kind: phaseSummaryKind, SessionID: sessionID})
	if err != nil {
		return "", err
	}
	wrotePhases := false
	for _, rec := range phases {
		end := obsInt(rec.Data, "end_step")
		if end <= floor || end > openLo {
			continue
		}
		if !wrotePhases {
			b.WriteString("PHASES:\n")
			wrotePhases = true
		}
		title, _ := rec.Data["title"].(string)
		summary, _ := rec.Data["summary"].(string)
		fmt.Fprintf(&b, "\n--- steps %d-%d: %s ---\n%s\n", obsInt(rec.Data, "start_step"), end, title, summary)
	}

	if strings.TrimSpace(openBlock) != "" {
		fmt.Fprintf(&b, "\nOPEN PHASE (recent activity, steps %d+):\n%s", openLo+1, openBlock)
	}

	return b.String(), nil
}

// openPhaseTailN is the default number of trailing steps rendered with their full
// expanded body (see expandStep) even when they carry a step summary.
const openPhaseTailN = 20

// openPhaseBodyCap bounds each rendered event body so a persisted trace (the
// compaction augmentation) can't be blown up by one giant paste. Generous enough
// that normal messages render "in full".
const openPhaseBodyCap = 2000

// FormatOpenPhase renders the session's final, ALWAYS-open phase through
// throughStep (negative = current step) as a per-step activity trace, and
// returns it plus openLo — the exclusive lower step bound of that phase (so a
// caller can render the phases at or below it as closed).
//
// Force-open rule: the open phase is the region after the last CLOSED phase. If
// steps exist after the last closed phase, that region is the open phase; if
// everything through throughStep is already phased, the LAST phase is re-opened
// so there is always a visible open phase.
//
// Each step renders as a header line ("step N: <step summary>", or "step N:" when
// unsummarized) optionally followed by an expanded body. The body is shown per
// expandStep (no usable summary, recent, external input, a verification
// change, or an offered result: a no-tool-call reply or a conclude call's
// result). In the body, user/agent/environment/child inputs, assistant
// messages and conclude results render in full (capped), other tool calls
// collapse to one-line verb/target briefs (one per line), and tool results are
// omitted entirely.
func FormatOpenPhase(ctx context.Context, store db.Store, runID, sessionID string, throughStep, tailN int) (block string, openLo int, err error) {
	if tailN <= 0 {
		tailN = openPhaseTailN
	}
	sess, err := store.GetSession(ctx, runID, sessionID)
	if err != nil {
		return "", 0, err
	}
	if throughStep < 0 {
		throughStep = sess.CurrentStep
	}

	events, err := store.GetEvents(ctx, runID, sessionID, db.EventFilter{
		CurrentContextOnly: true, EndStep: &throughStep,
	})
	if err != nil {
		return "", 0, err
	}
	events = db.KnownEvents(events) // no step headers for a newer binary's events

	// floor: everything at or below the latest compaction is subsumed by its
	// summary, so the open phase never reaches below it.
	floor := 0
	for _, rec := range events {
		if _, ok := rec.Event.(*event.CompactionEvent); ok && rec.Step > floor {
			floor = rec.Step
		}
	}

	// Compute openLo from the closed-phase boundaries above the floor.
	phases, err := store.GetObservations(ctx, runID, db.ObsFilter{Kind: phaseSummaryKind, SessionID: sessionID})
	if err != nil {
		return "", 0, err
	}
	var phaseEnds []int
	for _, rec := range phases {
		if end := obsInt(rec.Data, "end_step"); end > floor && end <= throughStep {
			phaseEnds = append(phaseEnds, end)
		}
	}
	sort.Ints(phaseEnds)
	openLo = floor
	if n := len(phaseEnds); n > 0 {
		if throughStep > phaseEnds[n-1] {
			openLo = phaseEnds[n-1] // real steps follow the last closed phase
		} else if n >= 2 {
			openLo = phaseEnds[n-2] // all phased: re-open the last phase
		} // single phase == throughStep: re-open from the floor
	}

	// Step summaries for the open range, keyed by step.
	stepSum := map[int]string{}
	if throughStep > openLo {
		lo := openLo + 1
		recs, err := store.GetObservations(ctx, runID, db.ObsFilter{
			Kind: stepSummaryKind, SessionID: sessionID, StartStep: &lo, EndStep: &throughStep,
		})
		if err != nil {
			return "", 0, err
		}
		for _, rec := range recs {
			if rec.Step != nil {
				s, _ := rec.Data["summary"].(string)
				stepSum[*rec.Step] = s
			}
		}
	}

	// Group open-range events by step (events are ordered step ASC, created ASC).
	byStep := map[int][]db.EventRecord{}
	var steps []int
	for _, rec := range events {
		if rec.Step <= openLo || rec.Step > throughStep {
			continue
		}
		if _, seen := byStep[rec.Step]; !seen {
			steps = append(steps, rec.Step)
		}
		byStep[rec.Step] = append(byStep[rec.Step], rec)
	}
	sort.Ints(steps)

	var b strings.Builder
	for _, step := range steps {
		recs := byStep[step]
		// A failed-summarization sentinel is not a usable summary: drop it from the
		// header and expand the step so the raw events show instead.
		summary := stepSum[step]
		hasSummary := summary != "" && !db.IsSummarizationFailure(summary)
		if hasSummary {
			fmt.Fprintf(&b, "step %d: %s\n", step, summary)
		} else {
			fmt.Fprintf(&b, "step %d:\n", step)
		}
		if expandStep(recs, step, throughStep, tailN, hasSummary) {
			renderStepBody(&b, recs)
		}
	}
	return b.String(), openLo, nil
}

// expandStep reports whether a step should render its full body (not just the
// summary header). We expand when there is no usable summary, when the step is
// within the last tailN steps, when it carries an external input (operator/
// agent/environment message, concluded child, recover marker), a change to the
// session's verification, or when it offers a result (a no-tool-call reply,
// or a conclude call's result) — the operator-facing summary of work, worth
// surfacing verbatim.
func expandStep(recs []db.EventRecord, step, throughStep, tailN int, hasSummary bool) bool {
	if !hasSummary || step > throughStep-tailN {
		return true
	}
	for _, rec := range recs {
		if db.IsInput(rec.Event) {
			return true
		}
		if _, ok := rec.Event.(*event.VerifyEvent); ok {
			return true // a change to its verification, or a verdict's outcome
		}
		if a, ok := rec.Event.(*event.AssistantEvent); ok {
			if r, offers := a.Offered(); offers && strings.TrimSpace(r) != "" {
				return true
			}
		}
	}
	return false
}

// concludeResult is the result a turn's conclude call gives ("" if it makes
// none, alone, or gives none).
func concludeResult(a *event.AssistantEvent) string {
	tc, ok := a.ConcludeCall()
	if !ok {
		return ""
	}
	return strings.TrimSpace(event.ConcludeResult(tc.Arguments))
}

// renderStepBody writes the economical multiline body for one step's events:
// inputs and assistant messages in full (capped), tool calls as one-line briefs,
// tool results omitted, compaction skipped (shown as the preamble).
func renderStepBody(b *strings.Builder, recs []db.EventRecord) {
	for _, rec := range recs {
		switch e := rec.Event.(type) {
		case *event.AssistantEvent:
			if txt := strings.TrimSpace(e.Content); txt != "" {
				writeBody(b, "assistant", txt)
			}
			// A conclude call's result is the session's result: in full, as a
			// reply is. Alongside other calls it failed, and reads as a brief.
			if result := concludeResult(e); result != "" {
				writeBody(b, "conclude", result)
			} else {
				for _, tc := range e.ToolCalls {
					fmt.Fprintf(b, "    · %s\n", toolsummary.Brief(tc.Name, tc.Arguments))
				}
			}
		case *event.UserEvent:
			label := "user"
			switch {
			case e.IsHarness():
				label = "amplio" // a conclusion-check nudge, not the operator
			case e.Loop != nil:
				label = "loop " + e.Loop.ID // the operator's prompt, re-sent
				if e.Loop.Version > 0 {
					label += fmt.Sprintf(", verification v%d", e.Loop.Version)
				}
			}
			writeBody(b, label, e.Content)
		case *event.LoopEvent:
			verb, ok := loopVerbs[e.Action]
			if !ok {
				verb = e.Action
			}
			label := fmt.Sprintf("loop %s %s", e.ID, verb)
			switch e.By {
			case event.ByOperator:
				label += " by the operator"
			case event.ByHarness:
				label += " by amplio"
			}
			writeBody(b, label, e.Body())
		case *event.MessageEvent:
			label := "message"
			if e.Sender != "" {
				label = "message from " + e.Sender
			}
			writeBody(b, label, e.Content)
		case *event.ChildResultEvent:
			writeBody(b, fmt.Sprintf("child %s %s", e.ChildSessionID, e.Verdict), e.Content)
		case *event.RecoverEvent:
			writeBody(b, "recover", e.Content)
		case *event.VerifyEvent:
			body := verifySummary(e)
			if o := e.Outcome; o != nil && o.Findings != "" {
				body += "\n" + o.Findings
			}
			writeBody(b, "verify", body)
		case *event.SystemEvent:
			label := "system"
			if e.Marker != "" {
				label = "system:" + e.Marker
			}
			writeBody(b, label, e.Content)
			// ToolResultEvent and CompactionEvent are intentionally omitted.
		}
	}
}

// loopVerbs says what each LoopEvent action did to the loop.
var loopVerbs = map[string]string{
	event.LoopSet: "set", event.LoopEdit: "changed", event.LoopStop: "stopped", event.LoopEnded: "ended",
}

// verifySummary is one line for a change to a session's verification.
func verifySummary(e *event.VerifyEvent) string {
	var parts []string
	switch e.Action {
	case event.VerifySet, event.VerifyReplace:
		criteria := e.Criteria
		if criteria == "" {
			criteria = "the current request"
		}
		parts = append(parts, e.Action+" by "+e.By+", against: "+criteria)
	case event.VerifyClear:
		parts = append(parts, "cleared by "+e.By)
	case event.VerifyStale:
		if o := e.Outcome; o != nil {
			return "stale verdict " + o.Verdict + " from verifier " + o.Verifier + ", ignored: " + e.Reason
		}
		parts = append(parts, e.Action)
	case event.VerifyWithdrawn:
		parts = append(parts, "withdrawn: "+e.Reason)
	case event.VerifyVerdict:
		if o := e.Outcome; o != nil && o.Stopped() {
			return "verifier " + o.Verifier + " stopped without a verdict: " + o.Verdict
		} else if o != nil {
			return "verdict " + o.Verdict + " from verifier " + o.Verifier
		}
		parts = append(parts, e.Action)
	default:
		parts = append(parts, e.Action)
	}
	if e.Verifier != "" {
		parts = append(parts, "verifier "+e.Verifier)
	}
	if e.Round > 0 {
		parts = append(parts, fmt.Sprintf("round %d", e.Round))
	}
	return strings.Join(parts, " · ")
}

// writeBody writes a labeled, indented, multiline block. The label prefixes the
// first line; continuation lines keep the same indent. Content is capped to keep
// a persisted trace bounded.
func writeBody(b *strings.Builder, label, content string) {
	content = strings.TrimRight(content, "\n")
	if content == "" {
		fmt.Fprintf(b, "    [%s]\n", label)
		return
	}
	content = util.TruncateRunes(content, openPhaseBodyCap)
	for i, ln := range strings.Split(content, "\n") {
		if i == 0 {
			fmt.Fprintf(b, "    [%s] %s\n", label, ln)
		} else {
			fmt.Fprintf(b, "    %s\n", ln)
		}
	}
}

// scanAnchors extracts the originating task (the step-0 user event) and the most
// recent prior compaction summary (with its step) from an ordered event slice.
func scanAnchors(events []db.EventRecord) (task, priorSummary string, priorStep int) {
	for _, rec := range events {
		switch e := rec.Event.(type) {
		case *event.UserEvent:
			if rec.Step == 0 && task == "" {
				task = e.Content
			}
		case *event.CompactionEvent:
			priorSummary, priorStep = e.Content, rec.Step
		}
	}
	return task, priorSummary, priorStep
}

func obsInt(m map[string]any, key string) int {
	switch v := m[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case int64:
		return int(v)
	}
	return 0
}

// --- session_steps ---

// Character caps of the one-line views: per event in session_steps and
// session_peek, and on session_peek's whole result.
const (
	stepsEventCap = 200
	peekEventCap  = 500
	peekBudget    = 32000
)

// fullStepsBudget bounds a full-mode session_steps result, in characters.
const fullStepsBudget = 32000

// fullStepsNoteRoom is kept free in a full-mode result for the note (and an
// event's header) that ends it when the events don't all fit.
const fullStepsNoteRoom = 300

// Reserve space for the next= line, including two decimal ints and 24 hex digits.
const fullStepsPageBody = fullStepsBudget - 80

type sessionStepsParams struct {
	SessionID string `json:"session_id" jsonschema:"required" jsonschema_description:"Session ID to inspect"`
	StartStep *int   `json:"start_step,omitempty" jsonschema_description:"Start step (inclusive)"`
	EndStep   *int   `json:"end_step,omitempty" jsonschema_description:"End step (inclusive)"`
	Full      bool   `json:"full,omitempty" jsonschema_description:"Show each event in full, line breaks kept, instead of one line cut to ~200 characters. Without a cursor, results over 32,000 characters stop at a step boundary or cut an oversized first step."`
	Cursor    string `json:"cursor,omitempty" jsonschema_description:"With full=true and both step bounds, use 'start' to page through even a single large event. Repeat with the same range and the first line's next value until next=end."`
	RunID     string `json:"run_id,omitempty" jsonschema_description:"Optional: a prior run's id to inspect instead of the current run."`
}

func SessionSteps(deps *Deps) *tool.Tool {
	return sessionSteps(deps, "", nil)
}

// SessionStepsThrough keeps the compactor from reading inputs that arrived
// after its boundary. Other sessions and runs have independent step numbers.
func SessionStepsThrough(deps *Deps, sessionID string, step int) *tool.Tool {
	return sessionSteps(deps, sessionID, &step)
}

func sessionSteps(deps *Deps, sessionID string, through *int) *tool.Tool {
	return &tool.Tool{
		Name: "session_steps",
		Description: fmt.Sprintf("View events in a session, optionally filtered by step range. Shows one line "+
			"per event with its step and type, cut to ~%d characters. Use full=true for details and "+
			"cursor='start' with both step bounds to page through large events.", stepsEventCap),
		ParamType: &sessionStepsParams{},
		Execute: func(ctx context.Context, args json.RawMessage) (*tool.Result, error) {
			params, errResult := tool.ParseArgs[sessionStepsParams](args)
			if errResult != nil {
				return errResult, nil
			}
			if params.Cursor != "" && (!params.Full || params.StartStep == nil || params.EndStep == nil ||
				*params.StartStep < 0 || *params.EndStep < *params.StartStep) {
				return &tool.Result{IsError: true, Content: "Paging requires full=true and 0 <= start_step <= end_step."}, nil
			}
			runID := deps.run(params.RunID)
			end := params.EndStep
			if through != nil && runID == deps.RunID && params.SessionID == sessionID && (end == nil || *end > *through) {
				end = through
			}
			events, err := deps.Store.GetEvents(ctx, runID, params.SessionID, db.EventFilter{
				StartStep: params.StartStep,
				EndStep:   end,
			})
			if err != nil {
				return &tool.Result{Content: fmt.Sprintf("Error: %s", err), IsError: true}, nil
			}
			if params.Cursor != "" {
				return fullEventsPage(db.KnownEvents(events), runID, params), nil
			}
			if len(events) == 0 {
				return &tool.Result{Content: fmt.Sprintf("No events in session %s for the given range.", params.SessionID)}, nil
			}

			var b strings.Builder
			fmt.Fprintf(&b, "Events in session %s", params.SessionID)
			if params.StartStep != nil || end != nil {
				fmt.Fprintf(&b, " (steps")
				if params.StartStep != nil {
					fmt.Fprintf(&b, " %d", *params.StartStep)
				}
				fmt.Fprint(&b, "-")
				if end != nil {
					fmt.Fprintf(&b, "%d", *end)
				}
				fmt.Fprint(&b, ")")
			}
			fmt.Fprintln(&b, ":")

			if params.Full {
				writeFullEvents(&b, db.KnownEvents(events))
				return &tool.Result{Content: b.String()}, nil
			}
			for _, e := range db.KnownEvents(events) {
				content := util.TruncateRunes(e.Event.ToText(), stepsEventCap)
				// Collapse newlines for compact display.
				content = strings.ReplaceAll(content, "\n", " ")
				fmt.Fprintf(&b, "  step=%d type=%-12s %s\n", e.Step, e.Event.EventType(), content)
			}
			return &tool.Result{Content: b.String()}, nil
		},
	}
}

func fullEventHeader(e db.EventRecord) string {
	return fmt.Sprintf("\n--- step %d · %s ---\n", e.Step, e.Event.EventType())
}

// fullEventsPage resumes at a byte within one rendered event. Events are append-only.
// Check the ordered IDs as well as the requested range so a late result in an
// earlier step can't silently shift a continuation onto a different event.
func fullEventsPage(events []db.EventRecord, runID string, p *sessionStepsParams) *tool.Result {
	cursor := func(index, offset int) string {
		h := sha256.New()
		fmt.Fprintf(h, "%q:%q:%d:%d:%d:%d", runID, p.SessionID, *p.StartStep, *p.EndStep, index, offset)
		for _, e := range events {
			fmt.Fprintf(h, ":%q", e.EventID)
		}
		return fmt.Sprintf("%d.%d.%x", index, offset, h.Sum(nil)[:12])
	}
	invalid := &tool.Result{IsError: true, Content: "Invalid or stale cursor. Restart with cursor=\"start\"."}
	var index, offset int
	if p.Cursor != "start" {
		_, err := fmt.Sscanf(p.Cursor, "%d.%d.", &index, &offset)
		if err != nil || index < 0 || index >= len(events) || offset < 0 || p.Cursor != cursor(index, offset) {
			return invalid
		}
	}

	var body strings.Builder
	room := fullStepsPageBody
	for ; index < len(events); index++ {
		e := events[index]
		block := fullEventHeader(e) + e.Event.ToText() + "\n"
		if offset >= len(block) || !utf8.RuneStart(block[offset]) {
			return invalid
		}
		for i := range block[offset:] {
			if room == 0 {
				body.WriteString(block[offset : offset+i])
				return &tool.Result{Content: "next=" + cursor(index, offset+i) + "\n" + body.String()}
			}
			room--
		}
		body.WriteString(block[offset:])
		offset = 0
	}
	return &tool.Result{Content: "next=end\n" + body.String()}
}

// writeFullEvents writes events in full while the result fits in
// fullStepsBudget. At the first that doesn't, it stops if an earlier step is
// shown, else cuts that event, as stopping would make no progress; either way
// the closing note's start_step is past the first event's step.
func writeFullEvents(b *strings.Builder, events []db.EventRecord) {
	if len(events) == 0 {
		return
	}
	first := events[0].Step
	used := utf8.RuneCountInString(b.String())
	for i, e := range events {
		header := fullEventHeader(e)
		text := e.Event.ToText()
		size := utf8.RuneCountInString(text)
		room := fullStepsBudget - fullStepsNoteRoom - used
		if n := utf8.RuneCountInString(header) + size + 1; n <= room {
			b.WriteString(header + text + "\n")
			used += n
			continue
		}
		if e.Step > first {
			again := ""
			if events[i-1].Step == e.Step {
				again = " (it shows this step's events above again)"
			}
			fmt.Fprintf(b, "\n[Stopped at the %d-character limit before the next event (step %d, %s, %d characters). Continue with start_step=%d%s.]\n",
				fullStepsBudget, e.Step, e.Event.EventType(), size, e.Step, again)
			return
		}
		// Two fewer, for the "…" and the line break after it: a cut event always
		// shows less than it holds.
		keep := max(room-utf8.RuneCountInString(header)-2, 0)
		b.WriteString(header + util.TruncateRunes(text, keep) + "\n")
		fmt.Fprintf(b, "\n[Cut at the %d-character limit: this event is %d characters and only the first %d are shown.",
			fullStepsBudget, size, keep)
		later := events[i+1:]
		sameStep := 0
		for sameStep < len(later) && later[sameStep].Step == e.Step {
			sameStep++
		}
		if sameStep == 1 {
			fmt.Fprintf(b, " 1 later event of step %d was left out.", e.Step)
		} else if sameStep > 1 {
			fmt.Fprintf(b, " %d later events of step %d were left out.", sameStep, e.Step)
		}
		if sameStep < len(later) {
			fmt.Fprintf(b, " Continue with start_step=%d.", e.Step+1)
		}
		b.WriteString("]\n")
		return
	}
}

// --- session_peek ---

type sessionPeekParams struct {
	SessionID  string `json:"session_id" jsonschema:"required" jsonschema_description:"Session ID to peek at"`
	LastNSteps int    `json:"last_n_steps,omitempty" jsonschema_description:"Number of recent steps to show (default 2, max 10)"`
	RunID      string `json:"run_id,omitempty" jsonschema_description:"Optional: a prior run's id to inspect instead of the current run."`
}

func SessionPeek(deps *Deps) *tool.Tool {
	return &tool.Tool{
		Name: "session_peek",
		Description: fmt.Sprintf("View the most recent events in a session (last N steps), one line per event "+
			"cut to ~%d characters. Use session_steps with full=true to read an event in full.", peekEventCap),
		ParamType: &sessionPeekParams{},
		Execute: func(ctx context.Context, args json.RawMessage) (*tool.Result, error) {
			params, errResult := tool.ParseArgs[sessionPeekParams](args)
			if errResult != nil {
				return errResult, nil
			}

			runID := deps.run(params.RunID)
			sess, err := deps.Store.GetSession(ctx, runID, params.SessionID)
			if err != nil {
				return &tool.Result{Content: fmt.Sprintf("Error: %s", err), IsError: true}, nil
			}

			n := params.LastNSteps
			if n <= 0 {
				n = 2
			}
			if n > 10 {
				n = 10
			}

			startStep := sess.CurrentStep - n
			if startStep < 0 {
				startStep = 0
			}
			events, err := deps.Store.GetEvents(ctx, runID, params.SessionID, db.EventFilter{
				StartStep: &startStep,
			})
			if err != nil {
				return &tool.Result{Content: fmt.Sprintf("Error: %s", err), IsError: true}, nil
			}
			if len(events) == 0 {
				return &tool.Result{Content: fmt.Sprintf("No events in session %s.", params.SessionID)}, nil
			}

			var b strings.Builder
			fmt.Fprintf(&b, "Recent events in %s (steps %d-%d):\n", params.SessionID, startStep, sess.CurrentStep)
			for _, e := range db.KnownEvents(events) {
				content := util.TruncateRunes(e.Event.ToText(), peekEventCap)
				content = strings.ReplaceAll(content, "\n", " ")
				fmt.Fprintf(&b, "  step=%d type=%-12s %s\n", e.Step, e.Event.EventType(), content)
			}
			out := b.String()
			if utf8.RuneCountInString(out) > peekBudget {
				return &tool.Result{Content: util.TruncateRunes(out, peekBudget) + "\n[...truncated...]"}, nil
			}
			return &tool.Result{Content: out}, nil
		},
	}
}
