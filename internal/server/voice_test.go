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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	amlog "amplio/internal/log"
	"amplio/internal/voice"
	"amplio/internal/voice/voicedefaults"

	"cloud.google.com/go/auth"
	"github.com/gorilla/websocket"
)

type fakeVoiceTokenProvider struct{}

func (fakeVoiceTokenProvider) Token(context.Context) (*auth.Token, error) {
	return &auth.Token{Value: "fake-token"}, nil
}

func newMockVertexVoiceServer(t *testing.T) *httptest.Server {
	t.Helper()
	upgrader := websocket.Upgrader{}
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ":generateContent") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"请帮我检查 git diff。"}]}}]}`))
			return
		}
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = ws.Close() }()
		var setup map[string]any
		if err := ws.ReadJSON(&setup); err != nil {
			return
		}
		_ = ws.WriteJSON(map[string]any{"setupComplete": map[string]any{}})
		for {
			var frame struct {
				RealtimeInput *struct {
					Audio       *map[string]any `json:"audio"`
					ActivityEnd map[string]any  `json:"activityEnd"`
				} `json:"realtimeInput"`
			}
			if err := ws.ReadJSON(&frame); err != nil {
				return
			}
			if frame.RealtimeInput == nil {
				continue
			}
			if frame.RealtimeInput.Audio != nil {
				_ = ws.WriteJSON(map[string]any{
					"serverContent": map[string]any{
						"interimInputTranscription": map[string]string{"text": "把 timeout 改成"},
					},
				})
			}
			if frame.RealtimeInput.ActivityEnd != nil {
				_ = ws.WriteJSON(map[string]any{
					"serverContent": map[string]any{
						"inputTranscription": map[string]string{"text": "把 timeout 改成 60 秒。"},
						"turnComplete":       true,
					},
				})
				return
			}
		}
	}))
}

func TestServer_VoiceUnconfiguredAndSettings(t *testing.T) {
	t.Parallel()
	srv, _, _ := newTestServer(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// GET /api/settings reports voice.enabled=false when unset.
	code, body := doReq(t, http.MethodGet, ts.URL+"/api/settings", "")
	if code != http.StatusOK {
		t.Fatalf("settings status %d: %s", code, body)
	}
	var st settingsDTO
	if err := json.Unmarshal(body, &st); err != nil {
		t.Fatal(err)
	}
	if st.Voice.Enabled || st.Voice.Live {
		t.Errorf("unconfigured settings.voice = %+v, want disabled", st.Voice)
	}

	// Unauthenticated requests get 401.
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/voice/transcribe", bytes.NewReader([]byte("x")))
	req.Header.Set("Content-Type", "audio/wav")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("unauthed transcribe = %d, want 401", resp.StatusCode)
	}

	// Authenticated request when unconfigured gets 501.
	req, _ = http.NewRequest(http.MethodPost, ts.URL+"/api/voice/transcribe?token=secret", bytes.NewReader([]byte("x")))
	req.Header.Set("Content-Type", "audio/wav")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotImplemented {
		t.Errorf("unconfigured transcribe = %d, want 501", resp.StatusCode)
	}
}

func TestServer_VoiceUnaryAndLiveEndToEnd(t *testing.T) {
	t.Parallel()
	mockVertex := newMockVertexVoiceServer(t)
	defer mockVertex.Close()

	vc, err := voice.NewClient(voice.Config{
		Project:     "demo-proj",
		Location:    "global",
		Model:       voicedefaults.Model,
		LiveModel:   voicedefaults.LiveModel,
		Mode:        "smart",
		Languages:   []string{"cmn-Hans-CN", "en-US"},
		BaseURL:     mockVertex.URL,
		WSBaseURL:   "ws" + strings.TrimPrefix(mockVertex.URL, "http"),
		TokenSource: fakeVoiceTokenProvider{},
	})
	if err != nil {
		t.Fatal(err)
	}

	srv, _, _ := newTestServer(t)
	srv.SetVoice(vc)
	// Wrap with production HTTPMiddleware so Hijack + skipGzip are both exercised!
	ts := httptest.NewServer(amlog.HTTPMiddleware(srv.Handler()))
	defer ts.Close()

	// 1. GET /api/settings reports voice enabled without leaking project.
	code, body := doReq(t, http.MethodGet, ts.URL+"/api/settings", "")
	if code != http.StatusOK {
		t.Fatalf("settings = %d: %s", code, body)
	}
	if strings.Contains(string(body), "demo-proj") {
		t.Errorf("settings leaked project name: %s", body)
	}
	var st settingsDTO
	if err := json.Unmarshal(body, &st); err != nil {
		t.Fatal(err)
	}
	if !st.Voice.Enabled || !st.Voice.Live || st.Voice.Mode != "smart" {
		t.Errorf("settings.voice = %+v", st.Voice)
	}

	// 2. Unary POST /api/voice/transcribe validates MIME & returns transcript.
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/voice/transcribe?token=secret", bytes.NewReader([]byte("opus-data")))
	req.Header.Set("Content-Type", "audio/webm;codecs=opus")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("unary status = %d", resp.StatusCode)
	}
	var uOut struct {
		Text string `json:"text"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&uOut); err != nil {
		t.Fatal(err)
	}
	if uOut.Text != "请帮我检查 git diff。" {
		t.Errorf("unary text = %q", uOut.Text)
	}

	// Bad content-type → 400.
	badReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/voice/transcribe?token=secret", bytes.NewReader([]byte("hi")))
	badReq.Header.Set("Content-Type", "text/plain")
	badResp, err := http.DefaultClient.Do(badReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest {
		t.Errorf("bad mime status = %d, want 400", badResp.StatusCode)
	}

	// 3. Cross-origin WebSocket upgrade must be rejected (403).
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/voice/live?token=secret"
	_, crossResp, crossErr := websocket.DefaultDialer.Dial(wsURL, http.Header{
		"Origin":          []string{"https://evil.example.com"},
		"Accept-Encoding": []string{"gzip"},
	})
	if crossErr == nil {
		t.Fatal("expected cross-origin WebSocket to fail")
	}
	if crossResp != nil {
		_ = crossResp.Body.Close()
		if crossResp.StatusCode != http.StatusForbidden {
			t.Errorf("cross-origin status = %d, want 403", crossResp.StatusCode)
		}
	}

	// 4. Same-origin live WebSocket with Accept-Encoding: gzip (proves skipGzip + Hijack!).
	ws, wsResp, err := websocket.DefaultDialer.Dial(wsURL, http.Header{
		"Origin":          []string{ts.URL},
		"Accept-Encoding": []string{"gzip"},
	})
	if wsResp != nil && wsResp.Body != nil {
		_ = wsResp.Body.Close()
	}
	if err != nil {
		t.Fatalf("live ws dial: %v", err)
	}
	defer func() { _ = ws.Close() }()

	var msg voiceLiveOut
	if err := ws.ReadJSON(&msg); err != nil || msg.Type != "ready" {
		t.Fatalf("expected ready, got (%+v, %v)", msg, err)
	}
	if err := ws.WriteMessage(websocket.BinaryMessage, make([]byte, 3200)); err != nil {
		t.Fatalf("write audio: %v", err)
	}
	if err := ws.ReadJSON(&msg); err != nil || msg.Type != "interim" || msg.Text != "把 timeout 改成" {
		t.Fatalf("expected interim, got (%+v, %v)", msg, err)
	}
	if err := ws.WriteJSON(voiceLiveIn{Type: "stop"}); err != nil {
		t.Fatalf("write stop: %v", err)
	}
	if err := ws.ReadJSON(&msg); err != nil || msg.Type != "final" || msg.Text != "把 timeout 改成 60 秒。" {
		t.Fatalf("expected final, got (%+v, %v)", msg, err)
	}
	if err := ws.ReadJSON(&msg); err != nil || msg.Type != "done" {
		t.Fatalf("expected done, got (%+v, %v)", msg, err)
	}
}

func TestServer_VoiceLiveUpstreamErrorReleasesSlot(t *testing.T) {
	t.Parallel()
	upgrader := websocket.Upgrader{}
	// Mock upstream that accepts setup then sends a top-level error on first audio chunk.
	mockVertex := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = ws.Close() }()
		var setup map[string]any
		if err := ws.ReadJSON(&setup); err != nil {
			return
		}
		_ = ws.WriteJSON(map[string]any{"setupComplete": map[string]any{}})
		for {
			var frame map[string]any
			if err := ws.ReadJSON(&frame); err != nil {
				return
			}
			if ri, ok := frame["realtimeInput"].(map[string]any); ok && ri["audio"] != nil {
				_ = ws.WriteJSON(map[string]any{"error": map[string]any{"message": "upstream boom"}})
				return
			}
		}
	}))
	defer mockVertex.Close()

	vc, err := voice.NewClient(voice.Config{
		Project:     "demo-proj",
		Location:    "us",
		LiveModel:   "gemini-transcribe-live-1",
		WSBaseURL:   "ws" + strings.TrimPrefix(mockVertex.URL, "http"),
		TokenSource: fakeVoiceTokenProvider{},
	})
	if err != nil {
		t.Fatal(err)
	}
	srv, _, _ := newTestServer(t)
	srv.SetVoice(vc)
	ts := httptest.NewServer(amlog.HTTPMiddleware(srv.Handler()))
	defer ts.Close()

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/voice/live?token=secret"
	// Reject non-http(s) Origin scheme.
	_, badResp, badErr := websocket.DefaultDialer.Dial(wsURL, http.Header{"Origin": []string{"file://" + strings.TrimPrefix(ts.URL, "http://")}})
	if badErr == nil {
		t.Fatal("expected file:// origin to be rejected")
	}
	if badResp != nil {
		_ = badResp.Body.Close()
		if badResp.StatusCode != http.StatusForbidden {
			t.Errorf("file:// origin status = %d, want 403", badResp.StatusCode)
		}
	}

	ws, wsResp, err := websocket.DefaultDialer.Dial(wsURL, http.Header{"Origin": []string{ts.URL}})
	if wsResp != nil && wsResp.Body != nil {
		_ = wsResp.Body.Close()
	}
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = ws.Close() }()
	_ = ws.SetReadDeadline(time.Now().Add(3 * time.Second))

	var msg voiceLiveOut
	if err := ws.ReadJSON(&msg); err != nil || msg.Type != "ready" {
		t.Fatalf("want ready, got (%+v, %v)", msg, err)
	}
	if err := ws.WriteMessage(websocket.BinaryMessage, make([]byte, 3200)); err != nil {
		t.Fatal(err)
	}
	if err := ws.ReadJSON(&msg); err != nil || msg.Type != "error" || !strings.Contains(msg.Error, "upstream boom") {
		t.Fatalf("want upstream error frame, got (%+v, %v)", msg, err)
	}
	// Server must close the WS promptly so voiceSem is released even if client never sends stop.
	_ = ws.SetReadDeadline(time.Now().Add(2 * time.Second))
	err = ws.ReadJSON(&msg)
	if err == nil {
		t.Fatalf("expected server to close ws after error, got extra frame %+v", msg)
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		t.Fatalf("timed out waiting for server to close ws after upstream error: %v", err)
	}
	// Wait briefly for the handler goroutine's deferred release() to finish after sending Close.
	deadline := time.Now().Add(2 * time.Second)
	for len(srv.voiceSem) > 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	for i := 0; i < maxConcurrentVoice; i++ {
		rel, ok := acquireSlot(srv.voiceSem)
		if !ok {
			t.Fatalf("voiceSem leaked after upstream error (slot %d busy)", i)
		}
		defer rel()
	}
}

func TestServer_VoiceSpeakStreamingAndValidation(t *testing.T) {
	t.Parallel()
	pcmPayload := []byte{1, 2, 3, 4, 5, 6, 7, 8}
	mockVertex := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, ":streamGenerateContent") {
			http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if strings.Contains(r.URL.Path, "gemini-3.8-flash:") {
			// Spoken brief rewrite mock
			_, _ = w.Write([]byte("data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"这是口语化总结。\"}]}}]}\n\n"))
			return
		}
		b64 := `{"candidates":[{"content":{"parts":[{"inlineData":{"mimeType":"audio/l16","data":"AQIDBAUGBwg="}}]}}]}`
		_, _ = w.Write([]byte("data: " + b64 + "\n\n"))
	}))
	defer mockVertex.Close()

	vc, err := voice.NewClient(voice.Config{
		Project:     "demo-proj",
		Location:    "us",
		BaseURL:     mockVertex.URL,
		TokenSource: fakeVoiceTokenProvider{},
		TTS: voice.TTSConfig{
			Enabled:       true,
			Model:         "gemini-3.8-flash-tts",
			Voice:         "Sulafat",
			Style:         "warm colleague",
			BriefModel:    "gemini-3.8-flash",
			BriefLocation: "global",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	srv, _, _ := newTestServer(t)
	srv.SetVoice(vc)
	ts := httptest.NewServer(amlog.HTTPMiddleware(srv.Handler()))
	defer ts.Close()

	// 1. Settings exposes voice.tts capabilities (without leaking project).
	code, body := doReq(t, http.MethodGet, ts.URL+"/api/settings", "")
	if code != http.StatusOK {
		t.Fatalf("settings = %d: %s", code, body)
	}
	var st settingsDTO
	if err := json.Unmarshal(body, &st); err != nil {
		t.Fatal(err)
	}
	if st.Voice.TTS == nil || !st.Voice.TTS.Enabled || !st.Voice.TTS.Brief || st.Voice.TTS.Voice != "Sulafat" {
		t.Fatalf("unexpected settings.voice.tts = %+v", st.Voice.TTS)
	}

	// 2. Unauthenticated request gets 401.
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/voice/speak", strings.NewReader(`{"text":"hello"}`))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthed speak = %d, want 401", resp.StatusCode)
	}

	// 3. Invalid mode / voice rejected with 400.
	for _, tc := range []struct {
		name string
		body string
	}{
		{"bad mode", `{"text":"hello","mode":"podcast"}`},
		{"bad voice", `{"text":"hello","voice":"../evil"}`},
	} {
		r, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/voice/speak", strings.NewReader(tc.body))
		r.Header.Set("Authorization", "Bearer secret")
		r.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if res.StatusCode != http.StatusBadRequest {
			t.Errorf("%s = %d, want 400", tc.name, res.StatusCode)
		}
	}

	// 4. Direct streaming returns raw L16 PCM with gzip bypassed.
	req2, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/voice/speak", strings.NewReader(`{"text":"你好 **Vertex AI**","mode":"direct"}`))
	req2.Header.Set("Authorization", "Bearer secret")
	req2.Header.Set("Accept-Encoding", "gzip")
	req2.Header.Set("Content-Type", "application/json")
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp2.Body.Close() }()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("direct speak status = %d", resp2.StatusCode)
	}
	if resp2.Header.Get("Content-Encoding") != "" {
		t.Errorf("expected gzip bypassed, got Content-Encoding=%q", resp2.Header.Get("Content-Encoding"))
	}
	if !strings.HasPrefix(resp2.Header.Get("Content-Type"), "audio/l16") {
		t.Errorf("Content-Type = %q, want audio/l16...", resp2.Header.Get("Content-Type"))
	}
	var got bytes.Buffer
	_, _ = got.ReadFrom(resp2.Body)
	if !bytes.Equal(got.Bytes(), pcmPayload) {
		t.Errorf("pcm = %v, want %v", got.Bytes(), pcmPayload)
	}

	// 5. Brief mode pipelines rewrite -> TTS cleanly.
	req3, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/voice/speak", strings.NewReader(`{"text":"| a | b |\n|---|---|\n| 1 | 2 |","mode":"brief"}`))
	req3.Header.Set("Authorization", "Bearer secret")
	req3.Header.Set("Content-Type", "application/json")
	resp3, err := http.DefaultClient.Do(req3)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp3.Body.Close() }()
	if resp3.StatusCode != http.StatusOK {
		t.Fatalf("brief speak status = %d", resp3.StatusCode)
	}
	got.Reset()
	_, _ = got.ReadFrom(resp3.Body)
	if !bytes.Equal(got.Bytes(), pcmPayload) {
		t.Errorf("brief pcm = %v, want %v", got.Bytes(), pcmPayload)
	}
}

func waitSemEmpty(t *testing.T, sem chan struct{}, name string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for len(sem) > 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if len(sem) != 0 {
		t.Fatalf("%s still has %d active slot(s)", name, len(sem))
	}
}

func TestServer_VoiceSpeakMidStreamAbort(t *testing.T) {
	t.Parallel()
	// Emit one valid PCM chunk, flush it so HTTP 200 headers are committed,
	// then emit a mid-stream SSE error. handleVoiceSpeak must abort the chunked
	// transfer via panic(http.ErrAbortHandler) so the client observes an I/O
	// error rather than a clean EOF with truncated audio.
	mockVertex := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		_, _ = w.Write([]byte(`data: {"candidates":[{"content":{"parts":[{"inlineData":{"mimeType":"audio/l16","data":"AQIDBA=="}}]}}]}` + "\n\n"))
		if flusher != nil {
			flusher.Flush()
		}
		_, _ = w.Write([]byte(`data: {"error":{"code":500,"message":"mid-stream failure"}}` + "\n\n"))
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer mockVertex.Close()

	vc, err := voice.NewClient(voice.Config{
		Project:     "demo-proj",
		BaseURL:     mockVertex.URL,
		TokenSource: fakeVoiceTokenProvider{},
		TTS:         voice.TTSConfig{Enabled: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	srv, _, _ := newTestServer(t)
	srv.SetVoice(vc)
	ts := httptest.NewServer(amlog.HTTPMiddleware(srv.Handler()))
	defer ts.Close()

	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/voice/speak", strings.NewReader(`{"text":"hello world","mode":"direct"}`))
	req.Header.Set("Authorization", "Bearer secret")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (headers flushed on chunk 1)", resp.StatusCode)
	}
	partial, readErr := io.ReadAll(resp.Body)
	if readErr == nil {
		t.Fatalf("expected truncated chunked stream error from http.ErrAbortHandler, got clean EOF with %d bytes", len(partial))
	}
	waitSemEmpty(t, srv.ttsSem, "ttsSem")
}

func TestServer_VoiceLiveCapsCancelAndFinalizeTimeout(t *testing.T) {
	t.Parallel()
	upgrader := websocket.Upgrader{}

	dialLive := func(t *testing.T, ts *httptest.Server) *websocket.Conn {
		t.Helper()
		wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/voice/live?token=secret"
		ws, resp, err := websocket.DefaultDialer.Dial(wsURL, http.Header{"Origin": []string{ts.URL}})
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		if err != nil {
			t.Fatalf("dial live ws: %v", err)
		}
		_ = ws.SetReadDeadline(time.Now().Add(3 * time.Second))
		var msg voiceLiveOut
		if err := ws.ReadJSON(&msg); err != nil || msg.Type != "ready" {
			_ = ws.Close()
			t.Fatalf("want ready, got (%+v, %v)", msg, err)
		}
		return ws
	}

	t.Run("duration cap finalizes and releases slot", func(t *testing.T) {
		t.Parallel()
		mockVertex := newMockVertexVoiceServer(t)
		defer mockVertex.Close()
		vc, err := voice.NewClient(voice.Config{
			Project:     "demo-proj",
			LiveModel:   voicedefaults.LiveModel,
			WSBaseURL:   "ws" + strings.TrimPrefix(mockVertex.URL, "http"),
			TokenSource: fakeVoiceTokenProvider{},
		})
		if err != nil {
			t.Fatal(err)
		}
		srv, _, _ := newTestServer(t)
		srv.SetVoice(vc)
		srv.voiceLimit.maxDuration = 60 * time.Millisecond
		ts := httptest.NewServer(amlog.HTTPMiddleware(srv.Handler()))
		defer ts.Close()

		ws := dialLive(t, ts)
		defer func() { _ = ws.Close() }()
		if err := ws.WriteMessage(websocket.BinaryMessage, make([]byte, 320)); err != nil {
			t.Fatal(err)
		}
		var sawFinal, sawDone bool
		for !sawDone {
			var msg voiceLiveOut
			if err := ws.ReadJSON(&msg); err != nil {
				t.Fatalf("read before done: %v", err)
			}
			if msg.Type == "final" {
				sawFinal = true
			}
			if msg.Type == "done" {
				sawDone = true
			}
		}
		if !sawFinal {
			t.Error("expected final transcript after duration cap")
		}
		waitSemEmpty(t, srv.voiceSem, "voiceSem")
	})

	t.Run("pcm byte cap finalizes without forwarding excess audio", func(t *testing.T) {
		t.Parallel()
		var audioFrames atomic.Int32
		mockVertex := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ws, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = ws.Close() }()
			var setup map[string]any
			if err := ws.ReadJSON(&setup); err != nil {
				return
			}
			_ = ws.WriteJSON(map[string]any{"setupComplete": map[string]any{}})
			for {
				var frame struct {
					RealtimeInput *struct {
						Audio       *map[string]any `json:"audio"`
						ActivityEnd map[string]any  `json:"activityEnd"`
					} `json:"realtimeInput"`
				}
				if err := ws.ReadJSON(&frame); err != nil {
					return
				}
				if frame.RealtimeInput == nil {
					continue
				}
				if frame.RealtimeInput.Audio != nil {
					audioFrames.Add(1)
				}
				if frame.RealtimeInput.ActivityEnd != nil {
					_ = ws.WriteJSON(map[string]any{
						"serverContent": map[string]any{
							"inputTranscription": map[string]string{"text": "capped"},
							"turnComplete":       true,
						},
					})
					return
				}
			}
		}))
		defer mockVertex.Close()

		vc, err := voice.NewClient(voice.Config{
			Project:     "demo-proj",
			LiveModel:   voicedefaults.LiveModel,
			WSBaseURL:   "ws" + strings.TrimPrefix(mockVertex.URL, "http"),
			TokenSource: fakeVoiceTokenProvider{},
		})
		if err != nil {
			t.Fatal(err)
		}
		srv, _, _ := newTestServer(t)
		srv.SetVoice(vc)
		srv.voiceLimit.maxPCMBytes = 1000
		ts := httptest.NewServer(amlog.HTTPMiddleware(srv.Handler()))
		defer ts.Close()

		ws := dialLive(t, ts)
		defer func() { _ = ws.Close() }()
		if err := ws.WriteMessage(websocket.BinaryMessage, make([]byte, 600)); err != nil {
			t.Fatal(err)
		}
		// Second frame pushes total over 1000 bytes -> must trigger EndAudio, not forward.
		if err := ws.WriteMessage(websocket.BinaryMessage, make([]byte, 600)); err != nil {
			t.Fatal(err)
		}
		var sawFinal, sawDone bool
		for !sawDone {
			var msg voiceLiveOut
			if err := ws.ReadJSON(&msg); err != nil {
				t.Fatalf("read: %v", err)
			}
			if msg.Type == "final" && msg.Text == "capped" {
				sawFinal = true
			}
			if msg.Type == "done" {
				sawDone = true
			}
		}
		if !sawFinal {
			t.Error("expected final transcript on PCM cap")
		}
		if got := audioFrames.Load(); got != 1 {
			t.Errorf("forwarded audio frames = %d, want 1", got)
		}
		waitSemEmpty(t, srv.voiceSem, "voiceSem")
	})

	t.Run("cancel closes upstream without activityEnd and releases slot", func(t *testing.T) {
		t.Parallel()
		var sawEnd atomic.Bool
		upstreamClosed := make(chan struct{})
		mockVertex := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer close(upstreamClosed)
			ws, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = ws.Close() }()
			var setup map[string]any
			if err := ws.ReadJSON(&setup); err != nil {
				return
			}
			_ = ws.WriteJSON(map[string]any{"setupComplete": map[string]any{}})
			for {
				var frame struct {
					RealtimeInput *struct {
						ActivityEnd map[string]any `json:"activityEnd"`
					} `json:"realtimeInput"`
				}
				if err := ws.ReadJSON(&frame); err != nil {
					return
				}
				if frame.RealtimeInput != nil && frame.RealtimeInput.ActivityEnd != nil {
					sawEnd.Store(true)
				}
			}
		}))
		defer mockVertex.Close()

		vc, err := voice.NewClient(voice.Config{
			Project:     "demo-proj",
			LiveModel:   voicedefaults.LiveModel,
			WSBaseURL:   "ws" + strings.TrimPrefix(mockVertex.URL, "http"),
			TokenSource: fakeVoiceTokenProvider{},
		})
		if err != nil {
			t.Fatal(err)
		}
		srv, _, _ := newTestServer(t)
		srv.SetVoice(vc)
		ts := httptest.NewServer(amlog.HTTPMiddleware(srv.Handler()))
		defer ts.Close()

		ws := dialLive(t, ts)
		defer func() { _ = ws.Close() }()
		if err := ws.WriteJSON(voiceLiveIn{Type: "cancel"}); err != nil {
			t.Fatal(err)
		}
		select {
		case <-upstreamClosed:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for upstream WS to close on cancel")
		}
		if sawEnd.Load() {
			t.Error("cancel must not send activityEnd")
		}
		waitSemEmpty(t, srv.voiceSem, "voiceSem")
	})

	t.Run("finalize timeout emits error and releases slot", func(t *testing.T) {
		t.Parallel()
		// Mock upstream that accepts activityEnd but never emits turnComplete.
		mockVertex := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ws, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = ws.Close() }()
			var setup map[string]any
			if err := ws.ReadJSON(&setup); err != nil {
				return
			}
			_ = ws.WriteJSON(map[string]any{"setupComplete": map[string]any{}})
			for {
				if _, _, err := ws.ReadMessage(); err != nil {
					return
				}
			}
		}))
		defer mockVertex.Close()

		vc, err := voice.NewClient(voice.Config{
			Project:     "demo-proj",
			LiveModel:   voicedefaults.LiveModel,
			WSBaseURL:   "ws" + strings.TrimPrefix(mockVertex.URL, "http"),
			TokenSource: fakeVoiceTokenProvider{},
		})
		if err != nil {
			t.Fatal(err)
		}
		srv, _, _ := newTestServer(t)
		srv.SetVoice(vc)
		srv.voiceLimit.finalizeMax = 80 * time.Millisecond
		ts := httptest.NewServer(amlog.HTTPMiddleware(srv.Handler()))
		defer ts.Close()

		ws := dialLive(t, ts)
		defer func() { _ = ws.Close() }()
		if err := ws.WriteJSON(voiceLiveIn{Type: "stop"}); err != nil {
			t.Fatal(err)
		}
		var msg voiceLiveOut
		if err := ws.ReadJSON(&msg); err != nil {
			t.Fatalf("read timeout error frame: %v", err)
		}
		if msg.Type != "error" || !strings.Contains(msg.Error, "timed out") {
			t.Fatalf("got (%+v), want error containing 'timed out'", msg)
		}
		waitSemEmpty(t, srv.voiceSem, "voiceSem")
	})
}
