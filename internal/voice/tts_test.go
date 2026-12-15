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
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestClient_SpeakStream_DirectAndRetryAndEvenAlignment(t *testing.T) {
	orig := retryDelays
	retryDelays = []time.Duration{time.Millisecond, time.Millisecond}
	t.Cleanup(func() { retryDelays = orig })

	var calls atomic.Int32
	var gotVoice string
	var gotStyle string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if n == 1 {
			http.Error(w, "rate limited", http.StatusTooManyRequests)
			return
		}
		var req ttsRequestBody
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		gotVoice = req.GenerationConfig.SpeechConfig.VoiceConfig.Voice
		if req.Contents[0].Parts[0].SpeechMetadata != nil {
			gotStyle = req.Contents[0].Parts[0].SpeechMetadata.Style
		}
		w.Header().Set("Content-Type", "text/event-stream")
		// Emit 3 bytes then 5 bytes to prove even-byte carry alignment.
		c1 := base64.StdEncoding.EncodeToString([]byte{1, 2, 3})
		c2 := base64.StdEncoding.EncodeToString([]byte{4, 5, 6, 7, 8})
		fmt.Fprintf(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"inlineData\":{\"mimeType\":\"audio/l16\",\"data\":%q}}]}}]}\n\n", c1)
		fmt.Fprintf(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"inlineData\":{\"mimeType\":\"audio/l16\",\"data\":%q}}]}}]}\n\n", c2)
	}))
	defer srv.Close()

	c, err := NewClient(Config{
		Project:     "demo",
		Location:    "us",
		BaseURL:     srv.URL,
		TokenSource: staticTokenProvider("tok"),
		TTS: TTSConfig{
			Enabled: true,
			Model:   "gemini-3.8-flash-tts",
			Voice:   "Sulafat",
			Style:   "warm colleague",
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	err = c.SpeakStream(context.Background(), SpeakRequest{
		Text:  "你好 **Vertex AI**",
		Mode:  "direct",
		Voice: "zh-cn-concierge-1",
	}, func(pcm []byte) error {
		if len(pcm)%2 != 0 {
			t.Errorf("received odd PCM chunk of length %d", len(pcm))
		}
		out.Write(pcm)
		return nil
	})
	if err != nil {
		t.Fatalf("SpeakStream: %v", err)
	}
	if calls.Load() != 2 {
		t.Errorf("calls = %d, want 2 (1 retry after 429)", calls.Load())
	}
	if gotVoice != "zh-cn-concierge-1" || gotStyle != "warm colleague" {
		t.Errorf("got voice=%q style=%q", gotVoice, gotStyle)
	}
	want := []byte{1, 2, 3, 4, 5, 6, 7, 8}
	if !bytes.Equal(out.Bytes(), want) {
		t.Errorf("pcm = %v, want %v", out.Bytes(), want)
	}
}

func TestClient_SpeakStream_BriefPipelinedAndDesignedVoiceOmitsStyle(t *testing.T) {
	t.Parallel()
	var ttsTexts []string
	var styleSeen string
	var briefGen briefGenConfig

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		if strings.Contains(r.URL.Path, "gemini-3.8-flash:") {
			var req briefRequestBody
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			briefGen = req.GenerationConfig
			// Stream thought part (must be ignored) + short para + 2nd para + final para.
			fmt.Fprint(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"internal thought\",\"thought\":true}]}}]}\n\n")
			fmt.Fprint(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"先说结论。\\n\\n这里有足够长的第二段内容用来触发流式分段，确保短段落不会卡住整个流水线，可以很快吐出音频。\\n\\n\"}]}}]}\n\n")
			fmt.Fprint(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"最后是下一步建议。\"}]}}]}\n\n")
			return
		}
		var req ttsRequestBody
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		ttsTexts = append(ttsTexts, req.Contents[0].Parts[0].Text)
		if req.Contents[0].Parts[0].SpeechMetadata != nil {
			styleSeen = req.Contents[0].Parts[0].SpeechMetadata.Style
		}
		c1 := base64.StdEncoding.EncodeToString([]byte{9, 10, 11, 12})
		fmt.Fprintf(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"inlineData\":{\"mimeType\":\"audio/l16\",\"data\":%q}}]}}]}\n\n", c1)
	}))
	defer srv.Close()

	c, err := NewClient(Config{
		Project:     "demo",
		Location:    "us",
		BaseURL:     srv.URL,
		TokenSource: staticTokenProvider("tok"),
		TTS: TTSConfig{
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

	var totalBytes int
	err = c.SpeakStream(context.Background(), SpeakRequest{
		Text:  "### Report\n| a | b |\n|---|---|\n| 1 | 2 |",
		Mode:  "brief",
		Voice: "voice_custom123",
	}, func(pcm []byte) error {
		totalBytes += len(pcm)
		return nil
	})
	if err != nil {
		t.Fatalf("SpeakStream brief: %v", err)
	}
	if len(ttsTexts) < 2 {
		t.Fatalf("expected pipelined >=2 TTS chunks, got %d: %v", len(ttsTexts), ttsTexts)
	}
	for _, txt := range ttsTexts {
		if strings.Contains(txt, "internal thought") {
			t.Errorf("thought text leaked into TTS: %q", txt)
		}
	}
	if styleSeen != "" {
		t.Errorf("custom designed voice_ should omit style, got %q", styleSeen)
	}
	// Thinking tokens count toward maxOutputTokens and MAX_TOKENS aborts
	// playback, so the cap must sit well above a typical ~600-token brief.
	if briefGen.MaxOutputTokens < 8192 || briefGen.ThinkingConfig == nil || briefGen.ThinkingConfig.ThinkingLevel != "LOW" {
		t.Errorf("brief generationConfig = %+v (thinking %+v), want maxOutputTokens >= 8192 with LOW thinking", briefGen, briefGen.ThinkingConfig)
	}
	// 2 chunks (4 bytes each) + 1 paragraph silence (8640 bytes) = 8648 bytes.
	if totalBytes != 4+paragraphPauseBytes+4 {
		t.Errorf("totalBytes = %d, want %d", totalBytes, 4+paragraphPauseBytes+4)
	}
}

func newTestTTSClient(t *testing.T, baseURL string) *Client {
	t.Helper()
	c, err := NewClient(Config{
		Project:     "demo",
		Location:    "us",
		BaseURL:     baseURL,
		TokenSource: staticTokenProvider("tok"),
		TTS: TTSConfig{
			Enabled:       true,
			Model:         "gemini-3.8-flash-tts",
			Voice:         "Sulafat",
			BriefModel:    "gemini-3.8-flash",
			BriefLocation: "global",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestClient_SpeakStream_NormalFinishReasonStop(t *testing.T) {
	t.Parallel()
	pcm1 := []byte{1, 2, 3, 4}
	pcm2 := []byte{5, 6, 7, 8}
	b1 := base64.StdEncoding.EncodeToString(pcm1)
	b2 := base64.StdEncoding.EncodeToString(pcm2)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		if strings.Contains(r.URL.Path, "gemini-3.8-flash:") {
			fmt.Fprint(w, "data: {\"candidates\":[{\"finishReason\":\"FINISH_REASON_UNSPECIFIED\",\"content\":{\"parts\":[{\"text\":\"Here is a brief summary.\"}]}}]}\n\n")
			fmt.Fprint(w, "data: {\"candidates\":[{\"finishReason\":\"STOP\",\"content\":{\"parts\":[{\"text\":\" All done.\"}]}}]}\n\n")
			return
		}
		fmt.Fprintf(w, "data: {\"candidates\":[{\"finishReason\":\"FINISH_REASON_UNSPECIFIED\",\"content\":{\"parts\":[{\"inlineData\":{\"mimeType\":\"audio/l16\",\"data\":%q}}]}}]}\n\n", b1)
		fmt.Fprintf(w, "data: {\"candidates\":[{\"finishReason\":\"STOP\",\"content\":{\"parts\":[{\"inlineData\":{\"mimeType\":\"audio/l16\",\"data\":%q}}]}}]}\n\n", b2)
		fmt.Fprint(w, "data: {\"candidates\":[{\"finishReason\":\"STOP\"}]}\n\n")
	}))
	defer srv.Close()

	c := newTestTTSClient(t, srv.URL)
	want := append(append([]byte{}, pcm1...), pcm2...)

	for _, mode := range []string{"direct", "brief"} {
		t.Run(mode, func(t *testing.T) {
			var out bytes.Buffer
			err := c.SpeakStream(context.Background(), SpeakRequest{
				Text: "Hello world.",
				Mode: mode,
			}, func(pcm []byte) error {
				out.Write(pcm)
				return nil
			})
			if err != nil {
				t.Fatalf("SpeakStream(%s): %v", mode, err)
			}
			if !bytes.Equal(out.Bytes(), want) {
				t.Errorf("pcm = %v, want %v", out.Bytes(), want)
			}
		})
	}
}

func TestClient_SpeakStream_SSEErrorDirect(t *testing.T) {
	orig := retryDelays
	retryDelays = []time.Duration{time.Millisecond, time.Millisecond}
	t.Cleanup(func() { retryDelays = orig })

	pcm1 := []byte{1, 2, 3, 4}
	b1 := base64.StdEncoding.EncodeToString(pcm1)

	t.Run("before_pcm_non_transient", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"error\":{\"code\":400,\"message\":\"bad tts input\",\"status\":\"INVALID_ARGUMENT\"}}\n\n")
		}))
		defer srv.Close()

		c := newTestTTSClient(t, srv.URL)
		var emitted int
		err := c.SpeakStream(context.Background(), SpeakRequest{Text: "Hello.", Mode: "direct"}, func(pcm []byte) error {
			emitted += len(pcm)
			return nil
		})
		if err == nil || !strings.Contains(err.Error(), "bad tts input") {
			t.Fatalf("err = %v, want error containing 'bad tts input'", err)
		}
		if calls.Load() != 1 {
			t.Errorf("calls = %d, want 1 (non-transient error must not retry)", calls.Load())
		}
		if emitted != 0 {
			t.Errorf("emitted = %d, want 0", emitted)
		}
	})

	t.Run("before_pcm_transient_retries", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			n := calls.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			if n == 1 {
				fmt.Fprint(w, "data: {\"error\":{\"code\":429,\"message\":\"quota exceeded\",\"status\":\"RESOURCE_EXHAUSTED\"}}\n\n")
				return
			}
			fmt.Fprintf(w, "data: {\"candidates\":[{\"finishReason\":\"STOP\",\"content\":{\"parts\":[{\"inlineData\":{\"mimeType\":\"audio/l16\",\"data\":%q}}]}}]}\n\n", b1)
		}))
		defer srv.Close()

		c := newTestTTSClient(t, srv.URL)
		var out bytes.Buffer
		err := c.SpeakStream(context.Background(), SpeakRequest{Text: "Hello.", Mode: "direct"}, func(pcm []byte) error {
			out.Write(pcm)
			return nil
		})
		if err != nil {
			t.Fatalf("SpeakStream: %v", err)
		}
		if calls.Load() != 2 {
			t.Errorf("calls = %d, want 2", calls.Load())
		}
		if !bytes.Equal(out.Bytes(), pcm1) {
			t.Errorf("pcm = %v, want %v", out.Bytes(), pcm1)
		}
	})

	t.Run("before_pcm_no_code_and_status_only", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			payload string
			want    string
		}{
			{"message_only", `{"error":{"message":"stream aborted"}}`, "stream aborted"},
			{"status_only", `{"error":{"status":"INTERNAL"}}`, "INTERNAL"},
			{"empty_error", `{"error":{}}`, "unknown upstream error"},
			{"non_http_code", `{"error":{"code":13,"message":"grpc internal"}}`, "code 13"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var calls atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					calls.Add(1)
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprintf(w, "data: %s\n\n", tc.payload)
				}))
				defer srv.Close()

				c := newTestTTSClient(t, srv.URL)
				err := c.SpeakStream(context.Background(), SpeakRequest{Text: "Hello.", Mode: "direct"}, func([]byte) error {
					return nil
				})
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("err = %v, want error containing %q", err, tc.want)
				}
				if calls.Load() != 1 {
					t.Errorf("calls = %d, want 1", calls.Load())
				}
			})
		}
	})

	t.Run("after_pcm_no_retry", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"inlineData\":{\"mimeType\":\"audio/l16\",\"data\":%q}}]}}]}\n\n", b1)
			fmt.Fprint(w, "data: {\"error\":{\"code\":503,\"message\":\"backend reset\",\"status\":\"UNAVAILABLE\"}}\n\n")
		}))
		defer srv.Close()

		c := newTestTTSClient(t, srv.URL)
		var out bytes.Buffer
		err := c.SpeakStream(context.Background(), SpeakRequest{Text: "Hello.", Mode: "direct"}, func(pcm []byte) error {
			out.Write(pcm)
			return nil
		})
		if err == nil || !strings.Contains(err.Error(), "backend reset") {
			t.Fatalf("err = %v, want error containing 'backend reset'", err)
		}
		if calls.Load() != 1 {
			t.Errorf("calls = %d, want 1 (must not retry after PCM emitted)", calls.Load())
		}
		if !bytes.Equal(out.Bytes(), pcm1) {
			t.Errorf("emitted pcm = %v, want %v before abort", out.Bytes(), pcm1)
		}
	})
}

func TestClient_SpeakStream_SSEErrorBrief(t *testing.T) {
	t.Parallel()
	pcm1 := []byte{1, 2, 3, 4}
	b1 := base64.StdEncoding.EncodeToString(pcm1)
	longPara := "This first spoken paragraph is definitely longer than forty runes so it flushes straight into TTS.\n\n"

	t.Run("before_text", func(t *testing.T) {
		t.Parallel()
		var ttsCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			if strings.Contains(r.URL.Path, "gemini-3.8-flash:") {
				fmt.Fprint(w, "data: {\"error\":{\"code\":500,\"message\":\"brief internal error\",\"status\":\"INTERNAL\"}}\n\n")
				return
			}
			ttsCalls.Add(1)
		}))
		defer srv.Close()

		c := newTestTTSClient(t, srv.URL)
		var emitted int
		err := c.SpeakStream(context.Background(), SpeakRequest{Text: "Hello.", Mode: "brief"}, func(pcm []byte) error {
			emitted += len(pcm)
			return nil
		})
		if err == nil || !strings.Contains(err.Error(), "brief internal error") {
			t.Fatalf("err = %v, want error containing 'brief internal error'", err)
		}
		if ttsCalls.Load() != 0 {
			t.Errorf("ttsCalls = %d, want 0", ttsCalls.Load())
		}
		if emitted != 0 {
			t.Errorf("emitted = %d, want 0", emitted)
		}
	})

	t.Run("after_paragraph_emitted", func(t *testing.T) {
		t.Parallel()
		var ttsCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			if strings.Contains(r.URL.Path, "gemini-3.8-flash:") {
				fmt.Fprintf(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":%q}]}}]}\n\n", longPara)
				fmt.Fprint(w, "data: {\"error\":{\"message\":\"brief stream interrupted\"}}\n\n")
				return
			}
			ttsCalls.Add(1)
			fmt.Fprintf(w, "data: {\"candidates\":[{\"finishReason\":\"STOP\",\"content\":{\"parts\":[{\"inlineData\":{\"mimeType\":\"audio/l16\",\"data\":%q}}]}}]}\n\n", b1)
		}))
		defer srv.Close()

		c := newTestTTSClient(t, srv.URL)
		var out bytes.Buffer
		err := c.SpeakStream(context.Background(), SpeakRequest{Text: "Hello.", Mode: "brief"}, func(pcm []byte) error {
			out.Write(pcm)
			return nil
		})
		if err == nil || !strings.Contains(err.Error(), "brief stream interrupted") {
			t.Fatalf("err = %v, want error containing 'brief stream interrupted'", err)
		}
		if ttsCalls.Load() != 1 {
			t.Errorf("ttsCalls = %d, want 1", ttsCalls.Load())
		}
		if !bytes.Equal(out.Bytes(), pcm1) {
			t.Errorf("emitted pcm = %v, want %v", out.Bytes(), pcm1)
		}
	})
}

func TestClient_SpeakStream_AbnormalFinishReasonDirect(t *testing.T) {
	t.Parallel()
	pcm1 := []byte{1, 2, 3, 4}
	pcm2 := []byte{5, 6, 7, 8}
	b1 := base64.StdEncoding.EncodeToString(pcm1)
	b2 := base64.StdEncoding.EncodeToString(pcm2)

	for _, reason := range []string{"MAX_TOKENS", "SAFETY", "RECITATION"} {
		for _, afterPCM := range []bool{false, true} {
			name := fmt.Sprintf("%s_afterPCM_%v", reason, afterPCM)
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				var calls atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					calls.Add(1)
					w.Header().Set("Content-Type", "text/event-stream")
					if afterPCM {
						fmt.Fprintf(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"inlineData\":{\"mimeType\":\"audio/l16\",\"data\":%q}}]}}]}\n\n", b1)
					}
					fmt.Fprintf(w, "data: {\"candidates\":[{\"finishReason\":%q,\"finishMessage\":\"truncated output\",\"content\":{\"parts\":[{\"inlineData\":{\"mimeType\":\"audio/l16\",\"data\":%q}}]}}]}\n\n", reason, b2)
				}))
				defer srv.Close()

				c := newTestTTSClient(t, srv.URL)
				var out bytes.Buffer
				err := c.SpeakStream(context.Background(), SpeakRequest{Text: "Hello.", Mode: "direct"}, func(pcm []byte) error {
					out.Write(pcm)
					return nil
				})
				if err == nil || !strings.Contains(err.Error(), reason) || !strings.Contains(err.Error(), "truncated output") {
					t.Fatalf("err = %v, want error containing %q and finishMessage", err, reason)
				}
				if calls.Load() != 1 {
					t.Errorf("calls = %d, want 1", calls.Load())
				}
				if afterPCM {
					if !bytes.Equal(out.Bytes(), pcm1) {
						t.Errorf("emitted pcm = %v, want %v (must not emit failing frame's audio)", out.Bytes(), pcm1)
					}
				} else if out.Len() != 0 {
					t.Errorf("emitted = %d bytes, want 0", out.Len())
				}
			})
		}
	}
}

func TestClient_SpeakStream_AbnormalFinishReasonBrief(t *testing.T) {
	t.Parallel()
	pcm1 := []byte{1, 2, 3, 4}
	b1 := base64.StdEncoding.EncodeToString(pcm1)
	longPara := "This first spoken paragraph is definitely longer than forty runes so it flushes straight into TTS.\n\n"

	for _, reason := range []string{"MAX_TOKENS", "SAFETY", "RECITATION"} {
		for _, afterPara := range []bool{false, true} {
			name := fmt.Sprintf("%s_afterPara_%v", reason, afterPara)
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				var ttsCalls atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "text/event-stream")
					if strings.Contains(r.URL.Path, "gemini-3.8-flash:") {
						if afterPara {
							fmt.Fprintf(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":%q}]}}]}\n\n", longPara)
						}
						fmt.Fprintf(w, "data: {\"candidates\":[{\"finishReason\":%q,\"content\":{\"parts\":[{\"text\":\"truncated tail that must not be spoken\"}]}}]}\n\n", reason)
						return
					}
					ttsCalls.Add(1)
					fmt.Fprintf(w, "data: {\"candidates\":[{\"finishReason\":\"STOP\",\"content\":{\"parts\":[{\"inlineData\":{\"mimeType\":\"audio/l16\",\"data\":%q}}]}}]}\n\n", b1)
				}))
				defer srv.Close()

				c := newTestTTSClient(t, srv.URL)
				var out bytes.Buffer
				err := c.SpeakStream(context.Background(), SpeakRequest{Text: "Hello.", Mode: "brief"}, func(pcm []byte) error {
					out.Write(pcm)
					return nil
				})
				if err == nil || !strings.Contains(err.Error(), reason) {
					t.Fatalf("err = %v, want error containing %q", err, reason)
				}
				if afterPara {
					if ttsCalls.Load() != 1 {
						t.Errorf("ttsCalls = %d, want 1", ttsCalls.Load())
					}
					if !bytes.Equal(out.Bytes(), pcm1) {
						t.Errorf("emitted pcm = %v, want %v", out.Bytes(), pcm1)
					}
				} else {
					if ttsCalls.Load() != 0 {
						t.Errorf("ttsCalls = %d, want 0", ttsCalls.Load())
					}
					if out.Len() != 0 {
						t.Errorf("emitted = %d bytes, want 0", out.Len())
					}
				}
			})
		}
	}
}
