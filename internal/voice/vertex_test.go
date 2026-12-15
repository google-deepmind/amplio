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

package voice

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"amplio/internal/voice/voicedefaults"

	"cloud.google.com/go/auth"
	"github.com/gorilla/websocket"
)

type staticTokenProvider string

func (s staticTokenProvider) Token(context.Context) (*auth.Token, error) {
	return &auth.Token{Value: string(s)}, nil
}

func TestCollapseCJKSpaces(t *testing.T) {
	for _, tc := range []struct {
		in, want string
	}{
		{"请 帮我 检查 一下 这个 git diff ， 然后 跑一遍 test 。", "请帮我检查一下这个 git diff，然后跑一遍 test。"},
		{"git diff ， git status", "git diff，git status"},
		{"把 Vertex AI 的 WebSocket 连接 改成 60 秒", "把 Vertex AI 的 WebSocket 连接改成 60 秒"},
		{"hello world 123", "hello world 123"},
		{"全角 １２３ 测试", "全角 １２３ 测试"},
		{"", ""},
	} {
		if got := CollapseCJKSpaces(tc.in); got != tc.want {
			t.Errorf("CollapseCJKSpaces(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestIsVocabEcho(t *testing.T) {
	vocab := []string{"timeout", "git diff", "Amplio", "Vertex AI"}
	if !isVocabEcho("'timeout', 'git diff', 'Amplio', 'Vertex AI'", vocab) {
		t.Error("expected pure quoted vocab list to be detected as echo")
	}
	if isVocabEcho("把 timeout 改成 60 秒，然后检查 git diff", vocab) {
		t.Error("real speech mentioning vocab terms must not be treated as echo")
	}
	if isVocabEcho("'timeout'", vocab) {
		t.Error("single term must not be suppressed")
	}
}

func TestVertexHost(t *testing.T) {
	for loc, want := range map[string]string{
		"":            "aiplatform.googleapis.com",
		"global":      "aiplatform.googleapis.com",
		"us":          "aiplatform.us.rep.googleapis.com",
		"US":          "aiplatform.us.rep.googleapis.com",
		"eu":          "aiplatform.eu.rep.googleapis.com",
		"us-central1": "us-central1-aiplatform.googleapis.com",
		"US-Central1": "us-central1-aiplatform.googleapis.com",
	} {
		if got := VertexHost(loc); got != want {
			t.Errorf("VertexHost(%q) = %q, want %q", loc, got, want)
		}
	}
}

func TestNormalizeMIMEType(t *testing.T) {
	for in, want := range map[string]string{
		"audio/webm;codecs=opus": "audio/webm",
		"AUDIO/WAV":              "audio/wav",
		"audio/x-wav":            "audio/wav",
		"audio/mp3":              "audio/mpeg",
		"audio/ogg; codecs=opus": "audio/ogg",
	} {
		got, err := NormalizeMIMEType(in)
		if err != nil || got != want {
			t.Errorf("NormalizeMIMEType(%q) = (%q, %v), want %q", in, got, err, want)
		}
	}
	if _, err := NormalizeMIMEType("text/plain"); err == nil {
		t.Error("expected text/plain to be rejected")
	}
}

func TestClient_Transcribe_HappyPathAndHeaders(t *testing.T) {
	var gotPath, gotAuth string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Errorf("decode body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"请 帮我 看一下 git diff 。"}]}}]}`))
	}))
	defer srv.Close()

	c, err := NewClient(Config{
		Project:     "demo-proj",
		Location:    "global",
		Model:       voicedefaults.Model,
		Mode:        "smart",
		Languages:   []string{"cmn-Hans-CN", "en-US"},
		Vocabulary:  []string{"git diff"},
		BaseURL:     srv.URL,
		TokenSource: staticTokenProvider("tok-123"),
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := c.Transcribe(context.Background(), TranscribeRequest{
		Audio:    []byte("fake-opus-bytes"),
		MIMEType: "audio/webm;codecs=opus",
	})
	if err != nil {
		t.Fatalf("Transcribe: %v", err)
	}
	if got != "请帮我看一下 git diff。" {
		t.Errorf("text = %q", got)
	}
	if gotPath != "/v1beta1/projects/demo-proj/locations/global/publishers/google/models/"+voicedefaults.Model+":generateContent" {
		t.Errorf("path = %q", gotPath)
	}
	if gotAuth != "Bearer tok-123" {
		t.Errorf("auth = %q", gotAuth)
	}
	gc := gotBody["generationConfig"].(map[string]any)
	atc := gc["audioTranscriptionConfig"].(map[string]any)
	if atc["mode"] != "SMART" {
		t.Errorf("mode = %v, want SMART", atc["mode"])
	}
}

func TestClient_Transcribe_VocabFailOpenAndEmptyRetry(t *testing.T) {
	origDelays := retryDelays
	retryDelays = []time.Duration{0, 0}
	t.Cleanup(func() { retryDelays = origDelays })

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		var body struct {
			GenerationConfig struct {
				ATC audioTranscriptionConfig `json:"audioTranscriptionConfig"`
			} `json:"generationConfig"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch n {
		case 1:
			// First call with vocab returns 400 → client should drop vocab and retry.
			if len(body.GenerationConfig.ATC.CustomVocabulary) == 0 {
				t.Error("call 1 expected vocabulary")
			}
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"invalid customVocabulary"}}`))
		case 2:
			// Second call without vocab returns empty → client retries once on NonSilent.
			if len(body.GenerationConfig.ATC.CustomVocabulary) != 0 {
				t.Error("call 2 expected empty vocabulary")
			}
			_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[]}}]}`))
		default:
			_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"recovered text"}]}}]}`))
		}
	}))
	defer srv.Close()

	c, err := NewClient(Config{
		Project:     "demo-proj",
		Vocabulary:  []string{"bad-term"},
		BaseURL:     srv.URL,
		TokenSource: staticTokenProvider("tok"),
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := c.Transcribe(context.Background(), TranscribeRequest{
		Audio:     []byte("speech"),
		MIMEType:  "audio/wav",
		NonSilent: true,
	})
	if err != nil {
		t.Fatalf("Transcribe: %v", err)
	}
	if got != "recovered text" {
		t.Errorf("got = %q, want %q", got, "recovered text")
	}
	if calls.Load() != 3 {
		t.Errorf("calls = %d, want 3", calls.Load())
	}
}

func TestClient_Transcribe_TransientRetry(t *testing.T) {
	origDelays := retryDelays
	retryDelays = []time.Duration{0, 0}
	t.Cleanup(func() { retryDelays = origDelays })

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"busy"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"ok"}]}}]}`))
	}))
	defer srv.Close()

	c, err := NewClient(Config{
		Project:     "demo-proj",
		BaseURL:     srv.URL,
		TokenSource: staticTokenProvider("tok"),
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := c.Transcribe(context.Background(), TranscribeRequest{
		Audio:    []byte("abc"),
		MIMEType: "audio/wav",
	})
	if err != nil || got != "ok" {
		t.Fatalf("Transcribe = (%q, %v), want (ok, nil)", got, err)
	}
}

func TestClient_StartLive_StreamingLifecycle(t *testing.T) {
	upgrader := websocket.Upgrader{}
	var gotActivityStart, gotAudio, gotActivityEnd atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer live-tok" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = ws.Close() }()

		// 1. Expect setup message before anything else.
		var setup map[string]any
		if err := ws.ReadJSON(&setup); err != nil {
			t.Errorf("read setup: %v", err)
			return
		}
		if _, ok := setup["setup"]; !ok {
			t.Errorf("expected setup envelope, got %v", setup)
			return
		}
		_ = ws.WriteJSON(map[string]any{"setupComplete": map[string]any{}})

		// 2. Read realtimeInput frames.
		for {
			var frame struct {
				RealtimeInput *struct {
					ActivityStart map[string]any `json:"activityStart"`
					ActivityEnd   map[string]any `json:"activityEnd"`
					Audio         *struct {
						MIMEType string `json:"mimeType"`
						Data     string `json:"data"`
					} `json:"audio"`
				} `json:"realtimeInput"`
			}
			if err := ws.ReadJSON(&frame); err != nil {
				return
			}
			if frame.RealtimeInput == nil {
				continue
			}
			if frame.RealtimeInput.ActivityStart != nil {
				gotActivityStart.Store(true)
			}
			if frame.RealtimeInput.Audio != nil {
				gotAudio.Store(true)
				_ = ws.WriteJSON(map[string]any{
					"serverContent": map[string]any{
						"interimInputTranscription": map[string]string{"text": "把 timeout 改成"},
					},
				})
			}
			if frame.RealtimeInput.ActivityEnd != nil {
				gotActivityEnd.Store(true)
				_ = ws.WriteJSON(map[string]any{
					"serverContent": map[string]any{
						"inputTranscription": map[string]string{"text": "把 timeout 改成 60 秒 。"},
						"turnComplete":       true,
					},
				})
				return
			}
		}
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	c, err := NewClient(Config{
		Project:     "demo-proj",
		Location:    "global",
		LiveModel:   voicedefaults.LiveModel,
		Mode:        "smart",
		Languages:   []string{"cmn-Hans-CN", "en-US"},
		WSBaseURL:   wsURL,
		TokenSource: staticTokenProvider("live-tok"),
	})
	if err != nil {
		t.Fatal(err)
	}

	sess, err := c.StartLive(context.Background(), LiveOptions{})
	if err != nil {
		t.Fatalf("StartLive: %v", err)
	}
	defer func() { _ = sess.Close() }()

	if err := sess.SendAudio(make([]byte, 3200)); err != nil {
		t.Fatalf("SendAudio: %v", err)
	}
	if err := sess.EndAudio(); err != nil {
		t.Fatalf("EndAudio: %v", err)
	}

	var sawInterim, sawFinal, sawDone bool
	for u := range sess.Updates() {
		if u.Err != nil {
			t.Fatalf("unexpected error update: %v", u.Err)
		}
		if !u.Final && u.Text == "把 timeout 改成" {
			sawInterim = true
		}
		if u.Final && u.Text == "把 timeout 改成 60 秒。" {
			sawFinal = true
		}
		if u.Done {
			sawDone = true
			break
		}
	}
	if !gotActivityStart.Load() || !gotAudio.Load() || !gotActivityEnd.Load() {
		t.Errorf("flags start=%v audio=%v end=%v", gotActivityStart.Load(), gotAudio.Load(), gotActivityEnd.Load())
	}
	if !sawInterim || !sawFinal || !sawDone {
		t.Errorf("events interim=%v final=%v done=%v", sawInterim, sawFinal, sawDone)
	}
}

func TestIsVocabSetupError(t *testing.T) {
	t.Parallel()
	for _, msg := range []string{
		"voice live unexpected setup response: invalid customVocabulary entry",
		"voice live await setupComplete: websocket: close 1007 (invalid payload data)",
		"voice live unexpected setup response: INVALID ARGUMENT in setup",
	} {
		if !isVocabSetupError(errors.New(msg)) {
			t.Errorf("isVocabSetupError(%q) = false, want true", msg)
		}
	}
	for _, msg := range []string{
		"voice live dial HTTP 403: permission denied",
		"voice live unexpected setup response: internal server error",
	} {
		if isVocabSetupError(errors.New(msg)) {
			t.Errorf("isVocabSetupError(%q) = true, want false", msg)
		}
	}
}

func TestClient_StartLive_VocabSetupRetry(t *testing.T) {
	t.Parallel()
	upgrader := websocket.Upgrader{}

	t.Run("retries without vocabulary on vocab setup error", func(t *testing.T) {
		t.Parallel()
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := attempts.Add(1)
			ws, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = ws.Close() }()
			var msg struct {
				Setup struct {
					InputAudioTranscription audioTranscriptionConfig `json:"inputAudioTranscription"`
				} `json:"setup"`
			}
			if err := ws.ReadJSON(&msg); err != nil {
				t.Errorf("attempt %d read setup: %v", n, err)
				return
			}
			if n == 1 {
				if len(msg.Setup.InputAudioTranscription.CustomVocabulary) == 0 {
					t.Error("attempt 1 expected customVocabulary")
				}
				_ = ws.WriteJSON(map[string]any{
					"error": map[string]any{"message": "invalid argument: customVocabulary term rejected"},
				})
				return
			}
			if len(msg.Setup.InputAudioTranscription.CustomVocabulary) != 0 {
				t.Errorf("attempt 2 expected empty customVocabulary, got %v", msg.Setup.InputAudioTranscription.CustomVocabulary)
			}
			_ = ws.WriteJSON(map[string]any{"setupComplete": map[string]any{}})
			for {
				if _, _, err := ws.ReadMessage(); err != nil {
					return
				}
			}
		}))
		defer srv.Close()

		c, err := NewClient(Config{
			Project:     "demo-proj",
			LiveModel:   voicedefaults.LiveModel,
			Vocabulary:  []string{"bad-term"},
			WSBaseURL:   "ws" + strings.TrimPrefix(srv.URL, "http"),
			TokenSource: staticTokenProvider("tok"),
		})
		if err != nil {
			t.Fatal(err)
		}
		sess, err := c.StartLive(context.Background(), LiveOptions{})
		if err != nil {
			t.Fatalf("StartLive should recover without vocabulary: %v", err)
		}
		_ = sess.Close()
		if got := attempts.Load(); got != 2 {
			t.Errorf("attempts = %d, want 2", got)
		}
	})

	t.Run("does not retry on non-vocab setup error", func(t *testing.T) {
		t.Parallel()
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			ws, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = ws.Close() }()
			var setup map[string]any
			if err := ws.ReadJSON(&setup); err != nil {
				return
			}
			_ = ws.WriteJSON(map[string]any{
				"error": map[string]any{"message": "permission denied"},
			})
		}))
		defer srv.Close()

		c, err := NewClient(Config{
			Project:     "demo-proj",
			LiveModel:   voicedefaults.LiveModel,
			Vocabulary:  []string{"Amplio"},
			WSBaseURL:   "ws" + strings.TrimPrefix(srv.URL, "http"),
			TokenSource: staticTokenProvider("tok"),
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.StartLive(context.Background(), LiveOptions{}); err == nil {
			t.Fatal("expected StartLive to fail on permission denied")
		}
		if got := attempts.Load(); got != 1 {
			t.Errorf("attempts = %d, want 1 (no vocab retry)", got)
		}
	})
}
