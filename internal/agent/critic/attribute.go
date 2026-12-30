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

package critic

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"amplio/internal/db"
)

// lessonAttributionKind marks a (run, lesson) pair as scored. The sentinel id is
// lesson_attribution-<lesson_id>, so each lesson is attributed at most once per
// run (even if loaded across multiple iterations).
const lessonAttributionKind = "lesson_attribution"

const lessonHandlePrefix = "lesson:"

// verdictDelta maps a lesson verdict to a score change. Asymmetric on purpose: a
// false "harmful" hurts the corpus more than a false "unhelpful", so harmful is
// penalized hardest. Verdicts are produced by the phase summarizer (which saw the
// raw events); attribution just applies the deltas — no LLM call here.
var verdictDelta = map[string]int{
	"helpful":   1,
	"neutral":   0,
	"unhelpful": -1,
	"harmful":   -3,
}

// AttributeLessons applies the score deltas for lessons the agent loaded during
// the run, at most once per (run, lesson). The per-lesson verdicts were produced
// inline by the phase summarizer (lesson_verdicts on each phase_summary, judged
// against the raw chunk events). Each session contributes its latest valid
// verdict for that lesson. Returns the number scored.
func AttributeLessons(ctx context.Context, deps Deps, runID string) (int, error) {
	if deps.LessonIndex == nil {
		return 0, nil // lessons system off
	}
	phases, err := deps.Store.GetObservations(ctx, runID, db.ObsFilter{Kind: phaseSummaryKind})
	if err != nil {
		return 0, fmt.Errorf("get phase summaries: %w", err)
	}
	votes := collectLessonVotes(phases)
	if len(votes) == 0 {
		return 0, nil
	}

	attributed, err := attributedIDs(ctx, deps.Store, runID)
	if err != nil {
		return 0, err
	}

	// Deterministic order so the pass is reproducible.
	ids := make([]string, 0, len(votes))
	for id := range votes {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	scored := 0
	for _, id := range ids {
		if attributed[id] {
			continue
		}
		if _, err := deps.Store.GetLesson(ctx, id); err != nil {
			continue // deleted/missing → nothing to score
		}
		verdict := votes[id].verdict()
		delta := verdictDelta[verdict]
		if delta != 0 {
			if err := deps.Store.AddToLessonScore(ctx, id, delta); err != nil {
				slog.Warn("attribute: add score failed", "lesson_id", id, "error", err)
				continue // don't sentinel a failed score; resume retries
			}
		}
		if err := deps.Store.AppendObservation(ctx, db.ObservationRecord{
			ObsID: lessonAttributionKind + "-" + id, RunID: runID, Kind: lessonAttributionKind,
			Data:      map[string]any{"verdict": verdict, "delta": delta, "votes": votes[id]},
			CreatedAt: time.Now().UTC(),
		}); err != nil {
			slog.Warn("attribute: write sentinel failed", "lesson_id", id, "error", err)
		}
		scored++
	}
	return scored, nil
}

// rawVerdict is a phase_summary lesson_verdicts entry.
type rawVerdict struct{ handle, verdict string }

// phaseVerdicts pulls the lesson_verdicts list out of a phase_summary's Data blob.
// Missing/old rows (no key) yield nil — back-compat for phase summaries written
// before inline verdicts existed.
func phaseVerdicts(m map[string]any) []rawVerdict {
	raw, ok := m["lesson_verdicts"].([]any)
	if !ok {
		return nil
	}
	out := make([]rawVerdict, 0, len(raw))
	for _, item := range raw {
		vm, ok := item.(map[string]any)
		if !ok {
			continue
		}
		out = append(out, rawVerdict{handle: obsStr(vm, "handle"), verdict: obsStr(vm, "verdict")})
	}
	return out
}

// lessonIDFromHandle returns the bare lesson id for a "lesson:<id>" handle, or ""
// for a skill/other handle. A handle with no recognized prefix is treated as a
// bare lesson id (some models drop the prefix).
func lessonIDFromHandle(handle string) string {
	h := strings.TrimSpace(handle)
	if h == "" || strings.HasPrefix(h, "skill:") {
		return ""
	}
	return strings.TrimPrefix(h, lessonHandlePrefix)
}

// lessonVotes counts sessions by verdict. Keep the counts in the attribution
// record so a split vote can be distinguished from unanimous neutrality.
type lessonVotes map[string]int

// verdict takes the median on the existing score scale (-3, -1, 0, +1).
// For an even split choose the point between the two middle scores closest
// to zero. A score moves only when a majority agrees on its direction.
func (v lessonVotes) verdict() string {
	negative := v["harmful"] + v["unhelpful"]
	half := (negative + v["neutral"] + v["helpful"]) / 2
	switch {
	case v["harmful"] > half:
		return "harmful"
	case negative > half:
		return "unhelpful"
	case v["helpful"] > half:
		return "helpful"
	default:
		return "neutral"
	}
}

// Step numbers are local to a session. Compare them only within a session,
// then count each session once per lesson, regardless of its name or length.
func collectLessonVotes(phases []db.ObservationRecord) map[string]lessonVotes {
	type key struct{ session, lesson string }
	type vote struct {
		step    int
		verdict string
	}
	latest := make(map[key]vote)
	for _, p := range phases {
		step := obsStep(p)
		for _, v := range phaseVerdicts(p.Data) {
			id := lessonIDFromHandle(v.handle)
			if _, ok := verdictDelta[v.verdict]; !ok || id == "" {
				continue
			}
			k := key{p.SessionID, id}
			if prev, ok := latest[k]; !ok || step >= prev.step {
				latest[k] = vote{step, v.verdict}
			}
		}
	}
	votes := make(map[string]lessonVotes)
	for k, v := range latest {
		if votes[k.lesson] == nil {
			votes[k.lesson] = make(lessonVotes)
		}
		votes[k.lesson][v.verdict]++
	}
	return votes
}

func obsStep(rec db.ObservationRecord) int {
	if rec.Step != nil {
		return *rec.Step
	}
	return 0
}

func attributedIDs(ctx context.Context, store db.Store, runID string) (map[string]bool, error) {
	recs, err := store.GetObservations(ctx, runID, db.ObsFilter{Kind: lessonAttributionKind})
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(recs))
	for _, r := range recs {
		if id, ok := strings.CutPrefix(r.ObsID, lessonAttributionKind+"-"); ok {
			out[id] = true
		}
	}
	return out, nil
}
