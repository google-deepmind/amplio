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

package server

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"amplio/internal/config"
	"amplio/internal/db"
	"amplio/internal/event"
)

func TestServer_ChatPagination_WalksAllStepsWithoutGapsOrDuplicates(t *testing.T) {
	t.Parallel()
	srv, _, store := newTestServer(t)
	ctx := t.Context()
	if err := store.CreateRun(ctx, db.RunRecord{RunID: testRun}); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateSession(ctx, db.SessionRecord{
		RunID: testRun, SessionID: "chatty-bot", AgentType: "chatbot", Status: db.SessionIdle,
	}); err != nil {
		t.Fatal(err)
	}
	// Step 0 bootstrap SystemEvent produces no chat bubble; verify it never
	// causes a phantom has_more=true on the final page.
	if _, err := store.AppendEvent(ctx, testRun, "chatty-bot", &event.SystemEvent{Content: "bootstrap"}); err != nil {
		t.Fatal(err)
	}

	// Create 12 steps, each producing 2 chat bubbles (user + assistant) + 1 tool_result.
	// Step 12 has token usage; step 5 also has an extra environment message (3 bubbles).
	for step := 1; step <= 12; step++ {
		if _, err := store.AdvanceStep(ctx, testRun, "chatty-bot"); err != nil {
			t.Fatal(err)
		}
		tcID := fmt.Sprintf("tc-%d", step)
		asst := &event.AssistantEvent{
			Content:   fmt.Sprintf("reply %d", step),
			ToolCalls: []event.ToolCall{{ID: tcID, Name: "bash"}},
		}
		if step == 12 {
			asst.Usage = &event.Usage{PromptTokens: 100, CompletionTokens: 20, TotalTokens: 120}
		}
		evs := []event.Event{
			&event.UserEvent{Content: fmt.Sprintf("prompt %d", step)},
			asst,
			&event.ToolResultEvent{ToolCallID: tcID, Content: "secret result"},
		}
		if step == 5 {
			evs = append(evs, &event.MessageEvent{
				Content: "env ping", Sender: "cron", SenderType: event.SenderTypeEnvironment,
			})
		}
		if err := store.FinalizeStep(ctx, testRun, "chatty-bot", step, evs); err != nil {
			t.Fatal(err)
		}
	}

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	base := ts.URL + "/api/runs/" + testRun + "/sessions/chatty-bot/chat"

	// Full unpaginated baseline for exact comparison.
	_, fullBody := doReq(t, http.MethodGet, base+"?token=secret", "")
	var full chatFeed
	if err := json.Unmarshal(fullBody, &full); err != nil {
		t.Fatal(err)
	}
	if len(full.Messages) != 25 {
		t.Fatalf("full messages = %d, want 25", len(full.Messages))
	}

	// Page backwards with limit=5 (odd number forces whole-step alignment).
	var pages [][]chatBubble
	var before int
	for pageNum := 0; pageNum < 20; pageNum++ {
		u := base + "?limit=5&token=secret"
		if before > 0 {
			u = fmt.Sprintf("%s?limit=5&before_step=%d&token=secret", base, before)
		}
		_, body := doReq(t, http.MethodGet, u, "")
		var feed chatFeed
		if err := json.Unmarshal(body, &feed); err != nil {
			t.Fatal(err)
		}
		if len(feed.Messages) == 0 {
			t.Fatalf("page %d returned 0 messages (phantom has_more)", pageNum)
		}
		if pageNum == 0 {
			if feed.Usage == nil || feed.Usage.TotalTokens != 120 {
				t.Errorf("first page usage = %+v, want total=120", feed.Usage)
			}
		} else if feed.Usage != nil {
			t.Errorf("older page %d unexpectedly returned usage: %+v", pageNum, feed.Usage)
		}
		// Tool results are pinned to their step, so every tool call must be marked completed.
		for _, m := range feed.Messages {
			for _, tc := range m.ToolCalls {
				if !tc.Completed {
					t.Errorf("page %d step %d tool call %s not marked completed", pageNum, m.Step, tc.ID)
				}
			}
		}
		pages = append(pages, feed.Messages)
		if !feed.HasMore {
			if feed.NextBeforeStep != 0 {
				t.Errorf("has_more=false but next_before_step=%d", feed.NextBeforeStep)
			}
			break
		}
		if feed.NextBeforeStep <= 0 || (before > 0 && feed.NextBeforeStep >= before) {
			t.Fatalf("cursor did not decrease: prev=%d next=%d", before, feed.NextBeforeStep)
		}
		before = feed.NextBeforeStep
	}

	// Reassemble oldest -> newest and compare event-for-event against full baseline.
	var stitched []chatBubble
	for i := len(pages) - 1; i >= 0; i-- {
		stitched = append(stitched, pages[i]...)
	}
	if len(stitched) != len(full.Messages) {
		t.Fatalf("stitched len = %d, want %d", len(stitched), len(full.Messages))
	}
	for i := range full.Messages {
		if stitched[i].EventID != full.Messages[i].EventID {
			t.Fatalf("mismatch at %d: got %s (step %d), want %s (step %d)",
				i, stitched[i].EventID, stitched[i].Step, full.Messages[i].EventID, full.Messages[i].Step)
		}
	}
}

func TestServer_ChatPagination_RespectsPhaseBoundary(t *testing.T) {
	t.Parallel()
	srv, _, store := newTestServer(t)
	ctx := t.Context()
	if err := store.CreateRun(ctx, db.RunRecord{RunID: testRun}); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateSession(ctx, db.SessionRecord{
		RunID: testRun, SessionID: "chatty-bot", AgentType: "chatbot", Status: db.SessionIdle,
	}); err != nil {
		t.Fatal(err)
	}
	for step := 1; step <= 6; step++ {
		if _, err := store.AdvanceStep(ctx, testRun, "chatty-bot"); err != nil {
			t.Fatal(err)
		}
		if err := store.FinalizeStep(ctx, testRun, "chatty-bot", step, []event.Event{
			&event.AssistantEvent{Content: fmt.Sprintf("step %d", step)},
		}); err != nil {
			t.Fatal(err)
		}
	}
	// Phase 1 (steps 1-3) rolls into a card; Phase 2 (steps 4-6) stays inline.
	for _, o := range []struct {
		id, title  string
		start, end int
	}{{"p1", "Phase 1", 1, 3}, {"p2", "Phase 2", 4, 6}} {
		if err := store.AppendObservation(ctx, db.ObservationRecord{
			ObsID: o.id, RunID: testRun, Kind: "phase_summary", SessionID: "chatty-bot",
			Data: map[string]any{"title": o.title, "start_step": o.start, "end_step": o.end},
		}); err != nil {
			t.Fatal(err)
		}
	}

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	base := ts.URL + "/api/runs/" + testRun + "/sessions/chatty-bot/chat"

	// Request limit=2: returns steps 5..6, has_more=true, next_before_step=5, phase_cards=[Phase 1].
	_, body := doReq(t, http.MethodGet, base+"?limit=2&token=secret", "")
	var p1 chatFeed
	if err := json.Unmarshal(body, &p1); err != nil {
		t.Fatal(err)
	}
	if len(p1.PhaseCards) != 1 || p1.PhaseCards[0].Title != "Phase 1" {
		t.Fatalf("phase_cards = %+v, want [Phase 1]", p1.PhaseCards)
	}
	if len(p1.Messages) != 2 || p1.Messages[0].Step != 5 || p1.Messages[1].Step != 6 {
		t.Fatalf("p1 messages = %+v, want steps 5,6", p1.Messages)
	}
	if !p1.HasMore || p1.NextBeforeStep != 5 {
		t.Fatalf("p1 cursor = (hasMore=%v, next=%d), want (true, 5)", p1.HasMore, p1.NextBeforeStep)
	}

	// Next page before_step=5: returns step 4 ONLY (stops at phase boundary 3), has_more=false.
	_, body = doReq(t, http.MethodGet, base+"?limit=2&before_step=5&token=secret", "")
	var p2 chatFeed
	if err := json.Unmarshal(body, &p2); err != nil {
		t.Fatal(err)
	}
	if len(p2.Messages) != 1 || p2.Messages[0].Step != 4 {
		t.Fatalf("p2 messages = %+v, want step 4 only", p2.Messages)
	}
	if p2.HasMore {
		t.Errorf("p2 has_more = true, want false (boundary reached)")
	}
	if len(p2.PhaseCards) != 0 {
		t.Errorf("p2 phase_cards = %+v, want empty on older page", p2.PhaseCards)
	}

	// Requesting before_step at or below boundary returns empty slice, not nil.
	_, body = doReq(t, http.MethodGet, base+"?limit=2&before_step=4&token=secret", "")
	var p3 chatFeed
	if err := json.Unmarshal(body, &p3); err != nil {
		t.Fatal(err)
	}
	if p3.Messages == nil || len(p3.Messages) != 0 || p3.HasMore {
		t.Errorf("p3 = %+v, want empty messages and has_more=false", p3)
	}
}

func TestServer_ChatPagination_NewestNilUsageDoesNotFallback(t *testing.T) {
	t.Parallel()
	srv, _, store := newTestServer(t)
	ctx := t.Context()
	if err := store.CreateRun(ctx, db.RunRecord{RunID: testRun}); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateSession(ctx, db.SessionRecord{
		RunID: testRun, SessionID: "chatty-bot", AgentType: "chatbot", Status: db.SessionIdle,
	}); err != nil {
		t.Fatal(err)
	}
	// Step 1 has usage; step 100 (across a step-window gap) has an AssistantEvent
	// with nil usage. Paginated /chat must match unpaginated: usage stays nil.
	if _, err := store.AdvanceStep(ctx, testRun, "chatty-bot"); err != nil {
		t.Fatal(err)
	}
	if err := store.FinalizeStep(ctx, testRun, "chatty-bot", 1, []event.Event{
		&event.AssistantEvent{
			Content: "old",
			Usage:   &event.Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.FinalizeStep(ctx, testRun, "chatty-bot", 100, []event.Event{
		&event.AssistantEvent{Content: "newest without usage"},
	}); err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	base := ts.URL + "/api/runs/" + testRun + "/sessions/chatty-bot/chat"

	_, body := doReq(t, http.MethodGet, base+"?limit=10&token=secret", "")
	var feed chatFeed
	if err := json.Unmarshal(body, &feed); err != nil {
		t.Fatal(err)
	}
	if feed.Usage != nil {
		t.Fatalf("usage = %+v, want nil (newest assistant turn had no usage)", feed.Usage)
	}
	if len(feed.Messages) != 2 {
		t.Fatalf("messages = %d, want 2", len(feed.Messages))
	}
}

func TestServer_GzipMiddleware_CompressesJSONAndBypassesSSE(t *testing.T) {
	t.Parallel()
	srv, _, store := newTestServer(t)
	ctx := t.Context()
	if err := store.CreateRun(ctx, db.RunRecord{RunID: testRun}); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateSession(ctx, db.SessionRecord{
		RunID: testRun, SessionID: "chatty-bot", AgentType: "chatbot", Status: db.SessionIdle,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AdvanceStep(ctx, testRun, "chatty-bot"); err != nil {
		t.Fatal(err)
	}
	if err := store.FinalizeStep(ctx, testRun, "chatty-bot", 1, []event.Event{
		&event.AssistantEvent{Content: strings.Repeat("compressible text ", 200)},
	}); err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// Disable Transport auto-decompression so we inspect the raw wire response.
	client := &http.Client{Transport: &http.Transport{DisableCompression: true}}

	// 1. JSON endpoint with Accept-Encoding: GZIP (case-insensitive) returns gzipped payload + Vary.
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+"/api/runs/"+testRun+"/sessions/chatty-bot/chat", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept-Encoding", "GZIP")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if got := resp.Header.Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", got)
	}
	if got := resp.Header.Get("Vary"); !strings.Contains(got, "Accept-Encoding") {
		t.Fatalf("Vary = %q, want Accept-Encoding", got)
	}
	gzr, err := gzip.NewReader(resp.Body)
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	raw, err := io.ReadAll(gzr)
	_ = gzr.Close()
	if err != nil {
		t.Fatalf("read gunzipped body: %v", err)
	}
	var feed chatFeed
	if err := json.Unmarshal(raw, &feed); err != nil {
		t.Fatalf("unmarshal gunzipped JSON: %v", err)
	}
	if len(feed.Messages) != 1 {
		t.Fatalf("messages = %d, want 1", len(feed.Messages))
	}

	// 2. Uncompressed JSON request (no Accept-Encoding or gzip;q=0) stays uncompressed
	//    but still advertises Vary: Accept-Encoding.
	for _, ae := range []string{"", "gzip;q=0", "br, gzip; q=0.000"} {
		noGzReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+"/api/runs/"+testRun+"/sessions/chatty-bot/chat", nil)
		if err != nil {
			t.Fatal(err)
		}
		if ae != "" {
			noGzReq.Header.Set("Accept-Encoding", ae)
		}
		noGzResp, err := client.Do(noGzReq)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, noGzResp.Body)
		noGzResp.Body.Close()
		if got := noGzResp.Header.Get("Content-Encoding"); got != "" {
			t.Fatalf("Accept-Encoding=%q: Content-Encoding = %q, want empty", ae, got)
		}
		if got := noGzResp.Header.Get("Vary"); !strings.Contains(got, "Accept-Encoding") {
			t.Fatalf("Accept-Encoding=%q: Vary = %q, want Accept-Encoding", ae, got)
		}
	}

	// 3. SSE endpoint with Accept-Encoding: gzip must NOT be gzip-wrapped.
	sseCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	sseReq, err := http.NewRequestWithContext(sseCtx, http.MethodGet, ts.URL+"/api/runs/"+testRun+"/stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	sseReq.Header.Set("Accept-Encoding", "gzip")
	sseResp, err := client.Do(sseReq)
	if err != nil {
		t.Fatal(err)
	}
	defer sseResp.Body.Close()
	if got := sseResp.Header.Get("Content-Encoding"); got != "" {
		t.Fatalf("SSE Content-Encoding = %q, want empty", got)
	}
	if ct := sseResp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("SSE Content-Type = %q, want text/event-stream", ct)
	}
}

// Not parallel: config.SetDataDir pins the data dir for the whole process.
func TestServer_GzipMiddleware_BypassesArtifactFile(t *testing.T) {
	config.SetDataDir(t.TempDir())
	t.Cleanup(func() { config.SetDataDir("") })
	srv, _, store := newTestServer(t)
	if err := store.CreateRun(t.Context(), db.RunRecord{RunID: testRun}); err != nil {
		t.Fatal(err)
	}
	base := config.ArtifactDir(testRun)
	if err := os.MkdirAll(base, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "note.txt"), []byte("artifact body"), 0o600); err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	client := &http.Client{Transport: &http.Transport{DisableCompression: true}}

	artReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+"/api/runs/"+testRun+"/artifacts/file/note.txt", nil)
	if err != nil {
		t.Fatal(err)
	}
	artReq.Header.Set("Accept-Encoding", "gzip")
	artResp, err := client.Do(artReq)
	if err != nil {
		t.Fatal(err)
	}
	defer artResp.Body.Close()
	if artResp.StatusCode != http.StatusOK {
		t.Fatalf("artifact status = %d, want 200", artResp.StatusCode)
	}
	if got := artResp.Header.Get("Content-Encoding"); got != "" {
		t.Fatalf("artifact file Content-Encoding = %q, want empty", got)
	}
	artBody, err := io.ReadAll(artResp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if string(artBody) != "artifact body" {
		t.Fatalf("artifact body = %q, want %q", string(artBody), "artifact body")
	}
}

func TestServer_GzipMiddleware_FlushStreamsCompressedChunk(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	h := withGzip(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, "chunk1\n")
		// ResponseController.Flush() must flush gzip.Writer, not bypass it.
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Errorf("ResponseController.Flush: %v", err)
		}
		<-release
		_, _ = io.WriteString(w, "chunk2\n")
	}))
	ts := httptest.NewServer(h)
	defer ts.Close()

	client := &http.Client{Transport: &http.Transport{DisableCompression: true}}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+"/stream-text", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept-Encoding", "gzip")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if got := resp.Header.Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", got)
	}
	gzr, err := gzip.NewReader(resp.Body)
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	defer gzr.Close()

	// chunk1 must arrive BEFORE we unblock the handler.
	buf := make([]byte, len("chunk1\n"))
	if _, err := io.ReadFull(gzr, buf); err != nil {
		close(release)
		t.Fatalf("read flushed chunk1 before handler exit: %v", err)
	}
	if string(buf) != "chunk1\n" {
		close(release)
		t.Fatalf("first chunk = %q, want %q", string(buf), "chunk1\n")
	}
	close(release)
	rest, err := io.ReadAll(gzr)
	if err != nil {
		t.Fatalf("read remaining gzip stream: %v", err)
	}
	if string(rest) != "chunk2\n" {
		t.Fatalf("second chunk = %q, want %q", string(rest), "chunk2\n")
	}
}

func TestServer_GzipMiddleware_AllowlistAndAcceptEncoding(t *testing.T) {
	t.Parallel()
	// Unknown binary MIME type is bypassed automatically even without a path rule.
	h := withGzip(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write([]byte("raw-binary"))
	}))
	rec := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/custom/bin", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	h.ServeHTTP(rec, req)
	if got := rec.Header().Get("Content-Encoding"); got != "" {
		t.Errorf("octet-stream Content-Encoding = %q, want empty", got)
	}
	if got := rec.Header().Get("Vary"); got != "" {
		t.Errorf("octet-stream Vary = %q, want empty", got)
	}

	// Verify Unwrap returns nil while compressing and raw writer when bypassed.
	raw := httptest.NewRecorder()
	gz := gzipWriterPool.Get().(*gzip.Writer)
	gz.Reset(raw)
	defer func() {
		gz.Reset(io.Discard)
		gzipWriterPool.Put(gz)
	}()
	grw := &gzipResponseWriter{ResponseWriter: raw, gz: gz}
	grw.Header().Set("Content-Type", "application/json")
	grw.WriteHeader(http.StatusOK)
	if grw.Unwrap() != nil {
		t.Error("Unwrap() returned raw writer while compressing, want nil")
	}
	bypassed := &gzipResponseWriter{ResponseWriter: raw, gz: nil, bypass: true}
	if bypassed.Unwrap() != raw {
		t.Error("Unwrap() did not return raw writer when bypassed")
	}

	// Multi-line Accept-Encoding headers.
	hdr := http.Header{"Accept-Encoding": {"br", "deflate, GZIP;q=0.5"}}
	if !acceptsGzip(hdr) {
		t.Error("acceptsGzip failed on multi-line uppercase GZIP")
	}
	if acceptsGzip(http.Header{"Accept-Encoding": {"gzip;q=0"}}) {
		t.Error("acceptsGzip accepted gzip;q=0")
	}
}

func TestServer_ChatPagination_RejectsInvalidQueryParams(t *testing.T) {
	t.Parallel()
	srv, _, store := newTestServer(t)
	ctx := t.Context()
	if err := store.CreateRun(ctx, db.RunRecord{RunID: testRun}); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateSession(ctx, db.SessionRecord{
		RunID: testRun, SessionID: "chatty-bot", AgentType: "chatbot", Status: db.SessionIdle,
	}); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	base := ts.URL + "/api/runs/" + testRun + "/sessions/chatty-bot/chat"

	for _, q := range []string{"limit=0", "limit=-5", "limit=abc", "limit=", "before_step=abc", "before_step="} {
		status, _ := doReq(t, http.MethodGet, base+"?"+q+"&token=secret", "")
		if status != http.StatusBadRequest {
			t.Errorf("GET ?%s status = %d, want 400", q, status)
		}
	}
}
