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

package gemini

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"amplio/internal/llm"

	"google.golang.org/genai"
)

func newTestServerProvider(t *testing.T, handler http.HandlerFunc, maxTokens int) (*provider, func()) {
	t.Helper()
	srv := httptest.NewServer(handler)
	client, err := genai.NewClient(t.Context(), &genai.ClientConfig{
		Backend:    genai.BackendVertexAI,
		Project:    "test-proj",
		Location:   "global",
		HTTPClient: srv.Client(),
		HTTPOptions: genai.HTTPOptions{
			BaseURL:    srv.URL,
			APIVersion: "v1beta1",
		},
	})
	if err != nil {
		srv.Close()
		t.Fatalf("genai.NewClient: %v", err)
	}
	p := &provider{
		client:      client,
		model:       "gemini-test",
		maxTokens:   maxTokens,
		imageLimits: vertexImageLimits,
	}
	return p, srv.Close
}

func testContToken(label string) string {
	return base64.StdEncoding.EncodeToString([]byte(label))
}

func zeroRetryDelay(t *testing.T) {
	t.Helper()
	old := baseRetryDelay
	baseRetryDelay = 0
	t.Cleanup(func() { baseRetryDelay = old })
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeSSEChunks(w http.ResponseWriter, chunks ...any) {
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	for _, ch := range chunks {
		b, _ := json.Marshal(ch)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
		if flusher != nil {
			flusher.Flush()
		}
	}
}

func TestCall_MultiHopContinuation(t *testing.T) {
	zeroRetryDelay(t)
	var mu sync.Mutex
	var reqBodies []map[string]any

	sigB64 := base64.StdEncoding.EncodeToString([]byte("final-sig"))
	tok1 := testContToken("hop-1")
	tok2 := testContToken("hop-2")
	hops := []map[string]any{
		{
			"candidates": []any{map[string]any{
				"content": map[string]any{
					"role":  "model",
					"parts": []any{map[string]any{"thought": true, "text": "thinking-1 "}},
				},
				"finishReason":      "CONTINUATION",
				"continuationToken": tok1,
			}},
			"usageMetadata": map[string]any{
				"promptTokenCount":        38281,
				"candidatesTokenCount":    0,
				"thoughtsTokenCount":      65536,
				"totalTokenCount":         103817,
				"cachedContentTokenCount": 30000,
			},
		},
		{
			"candidates": []any{map[string]any{
				"content": map[string]any{
					"role": "model",
					"parts": []any{
						map[string]any{"thought": true, "text": "thinking-2"},
						map[string]any{"text": "Hello, wor"},
					},
				},
				"finishReason":      "CONTINUATION",
				"continuationToken": tok2,
			}},
			"usageMetadata": map[string]any{
				"promptTokenCount":        103817,
				"candidatesTokenCount":    1000,
				"thoughtsTokenCount":      64536,
				"totalTokenCount":         169353,
				"cachedContentTokenCount": 100000,
			},
		},
		{
			"candidates": []any{map[string]any{
				"content": map[string]any{
					"role": "model",
					"parts": []any{
						map[string]any{"text": "ld!"},
						map[string]any{
							"functionCall":     map[string]any{"id": "fc_1", "name": "bash", "args": map[string]any{"command": "ls"}},
							"thoughtSignature": sigB64,
						},
					},
				},
				"finishReason": "STOP",
			}},
			"usageMetadata": map[string]any{
				"promptTokenCount":        169353,
				"candidatesTokenCount":    500,
				"thoughtsTokenCount":      2000,
				"totalTokenCount":         171853,
				"cachedContentTokenCount": 165000,
			},
		},
	}

	p, closeSrv := newTestServerProvider(t, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		idx := len(reqBodies)
		reqBodies = append(reqBodies, body)
		mu.Unlock()
		writeJSON(w, http.StatusOK, hops[idx])
	}, 1048576)
	defer closeSrv()

	resp, err := p.Call(t.Context(), llm.Request{
		Messages: []llm.Message{{Role: llm.RoleUser, Content: "solve hard problem"}},
	})
	if err != nil {
		t.Fatalf("Call: %v", err)
	}
	if len(reqBodies) != 3 {
		t.Fatalf("requests = %d, want 3", len(reqBodies))
	}
	if _, has := reqBodies[0]["continuationToken"]; has {
		t.Errorf("hop 1 unexpectedly carried continuationToken")
	}
	if got := reqBodies[1]["continuationToken"]; got != tok1 {
		t.Errorf("hop 2 continuationToken = %v, want %s", got, tok1)
	}
	if got := reqBodies[2]["continuationToken"]; got != tok2 {
		t.Errorf("hop 3 continuationToken = %v, want %s", got, tok2)
	}
	if resp.Thoughts != "thinking-1 thinking-2" {
		t.Errorf("Thoughts = %q, want %q", resp.Thoughts, "thinking-1 thinking-2")
	}
	if resp.Content != "Hello, world!" {
		t.Errorf("Content = %q, want %q", resp.Content, "Hello, world!")
	}
	if resp.StopReason != "STOP" {
		t.Errorf("StopReason = %q, want STOP", resp.StopReason)
	}
	if len(resp.ToolCalls) != 1 || resp.ToolCalls[0].Name != "bash" {
		t.Fatalf("ToolCalls = %+v, want 1 bash call", resp.ToolCalls)
	}
	if sigs := decodeSigs(resp.ProviderExtra); len(sigs) != 1 || sigs[0] != sigB64 {
		t.Errorf("sigs = %v, want [%s]", sigs, sigB64)
	}
	// PromptTokens/CacheReadTokens anchor on hop 1; completion and total sum all hops' output+thoughts.
	wantUsage := llm.Usage{
		PromptTokens:     38281,
		CacheReadTokens:  30000,
		CompletionTokens: 1500,
		TotalTokens:      38281 + 65536 + 65536 + 2500,
	}
	if resp.Usage != wantUsage {
		t.Errorf("Usage = %+v, want %+v", resp.Usage, wantUsage)
	}
}

func TestStream_MultiHopContinuation(t *testing.T) {
	zeroRetryDelay(t)
	var mu sync.Mutex
	var reqBodies []map[string]any
	tok1 := testContToken("sse-tok-1")

	p, closeSrv := newTestServerProvider(t, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		idx := len(reqBodies)
		reqBodies = append(reqBodies, body)
		mu.Unlock()

		switch idx {
		case 0:
			writeSSEChunks(w,
				map[string]any{
					"candidates": []any{map[string]any{
						"content": map[string]any{"role": "model", "parts": []any{map[string]any{"thought": true, "text": "step1 "}}},
					}},
				},
				map[string]any{
					"candidates": []any{map[string]any{
						"content":           map[string]any{"role": "model", "parts": []any{map[string]any{"text": "Part "}}},
						"finishReason":      "CONTINUATION",
						"continuationToken": tok1,
					}},
					"usageMetadata": map[string]any{
						"promptTokenCount":        1000,
						"candidatesTokenCount":    10,
						"thoughtsTokenCount":      65526,
						"totalTokenCount":         66536,
						"cachedContentTokenCount": 800,
					},
				},
			)
		case 1:
			writeSSEChunks(w,
				map[string]any{
					"candidates": []any{map[string]any{
						"content": map[string]any{"role": "model", "parts": []any{map[string]any{"thought": true, "text": "step2"}}},
					}},
				},
				map[string]any{
					"candidates": []any{map[string]any{
						"content":      map[string]any{"role": "model", "parts": []any{map[string]any{"text": "two."}}},
						"finishReason": "STOP",
					}},
					"usageMetadata": map[string]any{
						"promptTokenCount":        66536,
						"candidatesTokenCount":    20,
						"thoughtsTokenCount":      500,
						"totalTokenCount":         67056,
						"cachedContentTokenCount": 65000,
					},
				},
			)
		default:
			t.Errorf("unexpected extra hop %d", idx)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}, 1048576)
	defer closeSrv()

	stream, err := p.Stream(t.Context(), llm.Request{
		Messages: []llm.Message{{Role: llm.RoleUser, Content: "stream hard problem"}},
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	defer stream.Close()

	var streamedText, streamedThoughts strings.Builder
	for stream.Next() {
		ev := stream.Event()
		streamedText.WriteString(ev.DeltaText)
		streamedThoughts.WriteString(ev.DeltaThoughts)
	}
	if err := stream.Err(); err != nil {
		t.Fatalf("stream.Err: %v", err)
	}
	if len(reqBodies) != 2 {
		t.Fatalf("requests = %d, want 2", len(reqBodies))
	}
	if got := reqBodies[1]["continuationToken"]; got != tok1 {
		t.Errorf("hop 2 continuationToken = %v, want %s", got, tok1)
	}
	if streamedText.String() != "Part two." {
		t.Errorf("streamed text = %q, want %q", streamedText.String(), "Part two.")
	}
	if streamedThoughts.String() != "step1 step2" {
		t.Errorf("streamed thoughts = %q, want %q", streamedThoughts.String(), "step1 step2")
	}
	resp := stream.Response()
	if resp.Content != "Part two." || resp.Thoughts != "step1 step2" || resp.StopReason != "STOP" {
		t.Errorf("Response = %+v", resp)
	}
	wantUsage := llm.Usage{
		PromptTokens:     1000,
		CacheReadTokens:  800,
		CompletionTokens: 30,
		TotalTokens:      1000 + 65536 + 520,
	}
	if resp.Usage != wantUsage {
		t.Errorf("Usage = %+v, want %+v", resp.Usage, wantUsage)
	}
}

func TestStream_MaxTokensBudgetExtension(t *testing.T) {
	zeroRetryDelay(t)
	var mu sync.Mutex
	var maxOutputs []float64

	p, closeSrv := newTestServerProvider(t, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		gc, _ := body["generationConfig"].(map[string]any)
		mo, _ := gc["maxOutputTokens"].(float64)
		mu.Lock()
		idx := len(maxOutputs)
		maxOutputs = append(maxOutputs, mo)
		mu.Unlock()

		if idx == 0 {
			writeSSEChunks(w, map[string]any{
				"candidates": []any{map[string]any{
					"content":           map[string]any{"role": "model", "parts": []any{map[string]any{"thought": true, "text": "deep thought"}}},
					"finishReason":      "MAX_TOKENS",
					"continuationToken": testContToken("mt-tok-1"),
				}},
				"usageMetadata": map[string]any{
					"promptTokenCount":     500,
					"candidatesTokenCount": 0,
					"thoughtsTokenCount":   65536,
					"totalTokenCount":      66036,
				},
			})
			return
		}
		writeSSEChunks(w, map[string]any{
			"candidates": []any{map[string]any{
				"content":      map[string]any{"role": "model", "parts": []any{map[string]any{"text": "Final answer."}}},
				"finishReason": "STOP",
			}},
			"usageMetadata": map[string]any{
				"promptTokenCount":     66036,
				"candidatesTokenCount": 12,
				"thoughtsTokenCount":   100,
				"totalTokenCount":      66148,
			},
		})
	}, 65536)
	defer closeSrv()

	stream, err := p.Stream(t.Context(), llm.Request{
		Messages: []llm.Message{{Role: llm.RoleUser, Content: "think then answer"}},
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	defer stream.Close()
	for stream.Next() {
	}
	if err := stream.Err(); err != nil {
		t.Fatalf("stream.Err: %v", err)
	}
	if len(maxOutputs) != 2 || maxOutputs[0] != 65536 || maxOutputs[1] != 131072 {
		t.Fatalf("maxOutputs = %v, want [65536 131072]", maxOutputs)
	}
	resp := stream.Response()
	if resp.Content != "Final answer." || resp.StopReason != "STOP" {
		t.Errorf("Response = %+v", resp)
	}
}

func TestCall_MaxTokensBestEffortFallbackOnHopFailure(t *testing.T) {
	zeroRetryDelay(t)
	calls := 0
	p, closeSrv := newTestServerProvider(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			writeJSON(w, http.StatusOK, map[string]any{
				"candidates": []any{map[string]any{
					"content":           map[string]any{"role": "model", "parts": []any{map[string]any{"thought": true, "text": "only thoughts"}}},
					"finishReason":      "MAX_TOKENS",
					"continuationToken": testContToken("expired-tok"),
				}},
				"usageMetadata": map[string]any{
					"promptTokenCount":     200,
					"candidatesTokenCount": 0,
					"thoughtsTokenCount":   1024,
					"totalTokenCount":      1224,
				},
			})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error": map[string]any{"code": 400, "message": "continuation token expired"},
		})
	}, 1024)
	defer closeSrv()

	resp, err := p.Call(t.Context(), llm.Request{
		Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("expected best-effort fallback, got err: %v", err)
	}
	if resp.StopReason != "MAX_TOKENS" {
		t.Errorf("StopReason = %q, want MAX_TOKENS", resp.StopReason)
	}
	if resp.Usage.PromptTokens != 200 || resp.Usage.TotalTokens != 1224 {
		t.Errorf("Usage = %+v, want prompt=200 total=1224", resp.Usage)
	}
}

func TestCall_ContinuationHopTransientRetryAndPermanentFail(t *testing.T) {
	zeroRetryDelay(t)

	t.Run("503_on_hop_2_is_retried_in_place_with_same_token", func(t *testing.T) {
		var tokens []any
		retryTok := testContToken("retry-tok")
		p, closeSrv := newTestServerProvider(t, func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var body map[string]any
			_ = json.Unmarshal(raw, &body)
			tokens = append(tokens, body["continuationToken"])
			switch len(tokens) {
			case 1:
				writeJSON(w, http.StatusOK, map[string]any{
					"candidates": []any{map[string]any{
						"content":           map[string]any{"role": "model", "parts": []any{map[string]any{"text": "A"}}},
						"finishReason":      "CONTINUATION",
						"continuationToken": retryTok,
					}},
				})
			case 2:
				writeJSON(w, http.StatusServiceUnavailable, map[string]any{
					"error": map[string]any{"code": 503, "message": "UNAVAILABLE"},
				})
			default:
				writeJSON(w, http.StatusOK, map[string]any{
					"candidates": []any{map[string]any{
						"content":      map[string]any{"role": "model", "parts": []any{map[string]any{"text": "B"}}},
						"finishReason": "STOP",
					}},
				})
			}
		}, 1048576)
		defer closeSrv()

		resp, err := p.Call(t.Context(), llm.Request{
			Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}},
		})
		if err != nil {
			t.Fatalf("Call: %v", err)
		}
		if resp.Content != "AB" {
			t.Errorf("Content = %q, want AB", resp.Content)
		}
		if len(tokens) != 3 || tokens[1] != retryTok || tokens[2] != retryTok {
			t.Errorf("tokens = %v, want [nil %s %s]", tokens, retryTok, retryTok)
		}
	})

	t.Run("400_on_required_CONTINUATION_hop_fails_fast", func(t *testing.T) {
		calls := 0
		p, closeSrv := newTestServerProvider(t, func(w http.ResponseWriter, r *http.Request) {
			calls++
			if calls == 1 {
				writeJSON(w, http.StatusOK, map[string]any{
					"candidates": []any{map[string]any{
						"content":           map[string]any{"role": "model", "parts": []any{map[string]any{"text": "A"}}},
						"finishReason":      "CONTINUATION",
						"continuationToken": testContToken("bad-tok"),
					}},
				})
				return
			}
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error": map[string]any{"code": 400, "message": "bad token"},
			})
		}, 1048576)
		defer closeSrv()

		if _, err := p.Call(t.Context(), llm.Request{
			Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}},
		}); err == nil {
			t.Fatal("expected error on 400 continuation hop")
		}
		if calls != 2 {
			t.Errorf("calls = %d, want 2 (no retry on 400)", calls)
		}
	})
}

func TestContinuation_Guards(t *testing.T) {
	zeroRetryDelay(t)

	t.Run("CONTINUATION_without_token_stops_after_1_request", func(t *testing.T) {
		calls := 0
		p, closeSrv := newTestServerProvider(t, func(w http.ResponseWriter, r *http.Request) {
			calls++
			writeJSON(w, http.StatusOK, map[string]any{
				"candidates": []any{map[string]any{
					"content":      map[string]any{"role": "model", "parts": []any{map[string]any{"text": "partial"}}},
					"finishReason": "CONTINUATION",
				}},
			})
		}, 1048576)
		defer closeSrv()

		resp, err := p.Call(t.Context(), llm.Request{
			Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}},
		})
		if err != nil {
			t.Fatalf("Call: %v", err)
		}
		if calls != 1 || resp.Content != "partial" || resp.StopReason != "CONTINUATION" {
			t.Errorf("calls=%d resp=%+v", calls, resp)
		}
	})

	t.Run("CONTINUATION_without_token_on_hop_2_does_not_reuse_hop_1_token", func(t *testing.T) {
		var tokens []any
		tok1 := testContToken("hop-1")
		p, closeSrv := newTestServerProvider(t, func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var body map[string]any
			_ = json.Unmarshal(raw, &body)
			tokens = append(tokens, body["continuationToken"])
			cand := map[string]any{
				"content":      map[string]any{"role": "model", "parts": []any{map[string]any{"text": "x"}}},
				"finishReason": "CONTINUATION",
			}
			if len(tokens) == 1 {
				cand["continuationToken"] = tok1
			}
			writeJSON(w, http.StatusOK, map[string]any{"candidates": []any{cand}})
		}, 1048576)
		defer closeSrv()

		resp, err := p.Call(t.Context(), llm.Request{
			Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}},
		})
		if err != nil {
			t.Fatalf("Call: %v", err)
		}
		if len(tokens) != 2 || tokens[1] != tok1 || resp.Content != "xx" || resp.StopReason != "CONTINUATION" {
			t.Errorf("tokens=%v resp=%+v, want 2 requests ending CONTINUATION", tokens, resp)
		}
	})

	t.Run("multi_candidate_response_is_not_continued", func(t *testing.T) {
		calls := 0
		p, closeSrv := newTestServerProvider(t, func(w http.ResponseWriter, r *http.Request) {
			calls++
			writeJSON(w, http.StatusOK, map[string]any{
				"candidates": []any{
					map[string]any{"content": map[string]any{"role": "model", "parts": []any{map[string]any{"text": "A"}}}, "finishReason": "CONTINUATION", "continuationToken": testContToken("t1")},
					map[string]any{"content": map[string]any{"role": "model", "parts": []any{map[string]any{"text": "B"}}}, "finishReason": "CONTINUATION", "continuationToken": testContToken("t2")},
				},
			})
		}, 1048576)
		defer closeSrv()

		resp, err := p.Call(t.Context(), llm.Request{
			Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}},
		})
		if err != nil {
			t.Fatalf("Call: %v", err)
		}
		if calls != 1 || resp.Content != "A" {
			t.Errorf("calls=%d resp=%+v", calls, resp)
		}
	})

	t.Run("exceeding_maxContinuationHops_returns_error", func(t *testing.T) {
		old := maxContinuationHops
		maxContinuationHops = 3
		t.Cleanup(func() { maxContinuationHops = old })

		calls := 0
		p, closeSrv := newTestServerProvider(t, func(w http.ResponseWriter, r *http.Request) {
			calls++
			writeJSON(w, http.StatusOK, map[string]any{
				"candidates": []any{map[string]any{
					"content":           map[string]any{"role": "model", "parts": []any{map[string]any{"text": "x"}}},
					"finishReason":      "CONTINUATION",
					"continuationToken": testContToken("loop-tok"),
				}},
			})
		}, 1048576)
		defer closeSrv()

		_, err := p.Call(t.Context(), llm.Request{
			Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}},
		})
		if err == nil || !strings.Contains(err.Error(), "within 3 continuation requests") {
			t.Fatalf("err = %v, want max continuation hops error", err)
		}
		if calls != 3 {
			t.Errorf("calls = %d, want 3", calls)
		}
	})

	t.Run("empty_MAX_TOKENS_followed_by_empty_STOP_preserves_MAX_TOKENS", func(t *testing.T) {
		calls := 0
		p, closeSrv := newTestServerProvider(t, func(w http.ResponseWriter, r *http.Request) {
			calls++
			if calls == 1 {
				writeJSON(w, http.StatusOK, map[string]any{
					"candidates": []any{map[string]any{
						"content":           map[string]any{"role": "model", "parts": []any{map[string]any{"thought": true, "text": "thinking"}}},
						"finishReason":      "MAX_TOKENS",
						"continuationToken": testContToken("tok-empty"),
					}},
					"usageMetadata": map[string]any{"promptTokenCount": 100, "candidatesTokenCount": 0, "thoughtsTokenCount": 512, "totalTokenCount": 612},
				})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"candidates": []any{map[string]any{
					"content":      map[string]any{"role": "model", "parts": []any{}},
					"finishReason": "STOP",
				}},
				"usageMetadata": map[string]any{"promptTokenCount": 612, "candidatesTokenCount": 0, "thoughtsTokenCount": 0, "totalTokenCount": 612},
			})
		}, 512)
		defer closeSrv()

		resp, err := p.Call(t.Context(), llm.Request{
			Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}},
		})
		if err != nil {
			t.Fatalf("Call: %v", err)
		}
		if resp.StopReason != "MAX_TOKENS" {
			t.Errorf("StopReason = %q, want MAX_TOKENS (must not launder empty MAX_TOKENS into STOP)", resp.StopReason)
		}
	})
}

func TestStream_ContinuationErrorsAndBudgetCap(t *testing.T) {
	zeroRetryDelay(t)

	t.Run("503_on_stream_hop_2_retries_in_place_with_same_token", func(t *testing.T) {
		var mu sync.Mutex
		var tokens []any
		retryTok := testContToken("sse-retry")
		p, closeSrv := newTestServerProvider(t, func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var body map[string]any
			_ = json.Unmarshal(raw, &body)
			mu.Lock()
			tokens = append(tokens, body["continuationToken"])
			n := len(tokens)
			mu.Unlock()
			switch n {
			case 1:
				writeSSEChunks(w, map[string]any{
					"candidates": []any{map[string]any{
						"content":           map[string]any{"role": "model", "parts": []any{map[string]any{"text": "Hello "}}},
						"finishReason":      "CONTINUATION",
						"continuationToken": retryTok,
					}},
				})
			case 2:
				writeJSON(w, http.StatusServiceUnavailable, map[string]any{
					"error": map[string]any{"code": 503, "message": "UNAVAILABLE"},
				})
			default:
				writeSSEChunks(w, map[string]any{
					"candidates": []any{map[string]any{
						"content":      map[string]any{"role": "model", "parts": []any{map[string]any{"text": "world"}}},
						"finishReason": "STOP",
					}},
				})
			}
		}, 1048576)
		defer closeSrv()

		st, err := p.Stream(t.Context(), llm.Request{
			Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}},
		})
		if err != nil {
			t.Fatalf("Stream: %v", err)
		}
		defer st.Close()
		for st.Next() {
		}
		if err := st.Err(); err != nil {
			t.Fatalf("st.Err: %v", err)
		}
		if got := st.Response().Content; got != "Hello world" {
			t.Errorf("Content = %q, want Hello world", got)
		}
		if len(tokens) != 3 || tokens[1] != retryTok || tokens[2] != retryTok {
			t.Errorf("tokens = %v, want [nil %s %s]", tokens, retryTok, retryTok)
		}
	})

	t.Run("400_on_required_CONTINUATION_stream_hop_surfaces_error", func(t *testing.T) {
		var mu sync.Mutex
		calls := 0
		badTok := testContToken("sse-bad")
		p, closeSrv := newTestServerProvider(t, func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			calls++
			c := calls
			mu.Unlock()
			if c == 1 {
				writeSSEChunks(w, map[string]any{
					"candidates": []any{map[string]any{
						"content":           map[string]any{"role": "model", "parts": []any{map[string]any{"text": "partial"}}},
						"finishReason":      "CONTINUATION",
						"continuationToken": badTok,
					}},
				})
				return
			}
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error": map[string]any{"code": 400, "message": "bad token"},
			})
		}, 1048576)
		defer closeSrv()

		st, err := p.Stream(t.Context(), llm.Request{
			Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}},
		})
		if err != nil {
			t.Fatalf("Stream: %v", err)
		}
		defer st.Close()
		for st.Next() {
		}
		if st.Err() == nil {
			t.Fatal("expected stream error on 400 continuation hop")
		}
		if calls != 2 {
			t.Errorf("calls = %d, want 2", calls)
		}
	})

	t.Run("400_on_best_effort_MAX_TOKENS_stream_hop_falls_back_cleanly", func(t *testing.T) {
		var mu sync.Mutex
		calls := 0
		mtTok := testContToken("sse-mt-expired")
		p, closeSrv := newTestServerProvider(t, func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			calls++
			c := calls
			mu.Unlock()
			if c == 1 {
				writeSSEChunks(w, map[string]any{
					"candidates": []any{map[string]any{
						"content":           map[string]any{"role": "model", "parts": []any{map[string]any{"thought": true, "text": "thinking"}}},
						"finishReason":      "MAX_TOKENS",
						"continuationToken": mtTok,
					}},
					"usageMetadata": map[string]any{"promptTokenCount": 300, "candidatesTokenCount": 0, "thoughtsTokenCount": 1024, "totalTokenCount": 1324},
				})
				return
			}
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error": map[string]any{"code": 400, "message": "expired"},
			})
		}, 1024)
		defer closeSrv()

		st, err := p.Stream(t.Context(), llm.Request{
			Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}},
		})
		if err != nil {
			t.Fatalf("Stream: %v", err)
		}
		defer st.Close()
		for st.Next() {
		}
		if err := st.Err(); err != nil {
			t.Fatalf("expected clean fallback, got err: %v", err)
		}
		resp := st.Response()
		if resp.StopReason != "MAX_TOKENS" || resp.Usage.PromptTokens != 300 || resp.Usage.TotalTokens != 1324 {
			t.Errorf("resp = %+v", resp)
		}
	})

	t.Run("MAX_TOKENS_budget_extension_stops_at_maxPinnedBudgetHops", func(t *testing.T) {
		old := maxPinnedBudgetHops
		maxPinnedBudgetHops = 2
		t.Cleanup(func() { maxPinnedBudgetHops = old })

		var mu sync.Mutex
		var maxOutputs []float64
		p, closeSrv := newTestServerProvider(t, func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var body map[string]any
			_ = json.Unmarshal(raw, &body)
			gc, _ := body["generationConfig"].(map[string]any)
			mo, _ := gc["maxOutputTokens"].(float64)
			mu.Lock()
			maxOutputs = append(maxOutputs, mo)
			n := len(maxOutputs)
			mu.Unlock()
			writeJSON(w, http.StatusOK, map[string]any{
				"candidates": []any{map[string]any{
					"content":           map[string]any{"role": "model", "parts": []any{map[string]any{"thought": true, "text": "still thinking"}}},
					"finishReason":      "MAX_TOKENS",
					"continuationToken": testContToken(fmt.Sprintf("hop-%d", n)),
				}},
				"usageMetadata": map[string]any{"promptTokenCount": 100, "candidatesTokenCount": 0, "thoughtsTokenCount": 1024, "totalTokenCount": 1124},
			})
		}, 1024)
		defer closeSrv()

		resp, err := p.Call(t.Context(), llm.Request{
			Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}},
		})
		if err != nil {
			t.Fatalf("Call: %v", err)
		}
		// 1 initial + 2 pinned budget hops = 3 total requests (1024 -> 2048 -> 3072).
		if len(maxOutputs) != 3 || maxOutputs[0] != 1024 || maxOutputs[1] != 2048 || maxOutputs[2] != 3072 {
			t.Fatalf("maxOutputs = %v, want [1024 2048 3072]", maxOutputs)
		}
		if resp.StopReason != "MAX_TOKENS" {
			t.Errorf("StopReason = %q, want MAX_TOKENS", resp.StopReason)
		}
	})

	t.Run("stale_checkpoint_token_cleared_when_terminal_MAX_TOKENS_arrives_without_token", func(t *testing.T) {
		var mu sync.Mutex
		calls := 0
		ckptTok := testContToken("checkpoint-1")
		p, closeSrv := newTestServerProvider(t, func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			calls++
			mu.Unlock()
			writeSSEChunks(w,
				map[string]any{
					"candidates": []any{map[string]any{
						"content":           map[string]any{"role": "model", "parts": []any{map[string]any{"text": "part1"}}},
						"continuationToken": ckptTok,
					}},
				},
				map[string]any{
					"candidates": []any{map[string]any{
						"content":      map[string]any{"role": "model", "parts": []any{map[string]any{"text": "-part2"}}},
						"finishReason": "MAX_TOKENS",
					}},
					"usageMetadata": map[string]any{"promptTokenCount": 100, "candidatesTokenCount": 10, "thoughtsTokenCount": 500, "totalTokenCount": 610},
				},
			)
		}, 512)
		defer closeSrv()

		st, err := p.Stream(t.Context(), llm.Request{
			Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}},
		})
		if err != nil {
			t.Fatalf("Stream: %v", err)
		}
		defer st.Close()
		for st.Next() {
		}
		if err := st.Err(); err != nil {
			t.Fatalf("st.Err: %v", err)
		}
		if calls != 1 {
			t.Errorf("calls = %d, want 1 (must not resume from stale checkpoint token)", calls)
		}
		if got := st.Response().Content; got != "part1-part2" {
			t.Errorf("Content = %q, want part1-part2", got)
		}
	})

	t.Run("context_cancel_is_not_swallowed_on_best_effort_MAX_TOKENS_hop", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		mtTok := testContToken("cancel-mt")
		p, closeSrv := newTestServerProvider(t, func(w http.ResponseWriter, r *http.Request) {
			cancel()
			writeJSON(w, http.StatusOK, map[string]any{
				"candidates": []any{map[string]any{
					"content":           map[string]any{"role": "model", "parts": []any{map[string]any{"thought": true, "text": "thinking"}}},
					"finishReason":      "MAX_TOKENS",
					"continuationToken": mtTok,
				}},
				"usageMetadata": map[string]any{"promptTokenCount": 100, "candidatesTokenCount": 0, "thoughtsTokenCount": 1024, "totalTokenCount": 1124},
			})
		}, 1024)
		defer closeSrv()

		if _, err := p.Call(ctx, llm.Request{
			Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}},
		}); err == nil {
			t.Fatal("expected context canceled error, got nil")
		}
	})

	t.Run("Close_prevents_Next_from_opening_a_continuation_hop", func(t *testing.T) {
		var mu sync.Mutex
		calls := 0
		tok := testContToken("close-hop")
		p, closeSrv := newTestServerProvider(t, func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			calls++
			mu.Unlock()
			writeSSEChunks(w, map[string]any{
				"candidates": []any{map[string]any{
					"content":           map[string]any{"role": "model", "parts": []any{map[string]any{"text": "chunk"}}},
					"finishReason":      "CONTINUATION",
					"continuationToken": tok,
				}},
			})
		}, 1048576)
		defer closeSrv()

		st, err := p.Stream(t.Context(), llm.Request{
			Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}},
		})
		if err != nil {
			t.Fatalf("Stream: %v", err)
		}
		if !st.Next() {
			t.Fatal("expected first chunk")
		}
		st.Close()
		if st.Next() {
			t.Fatal("expected Next() == false after Close()")
		}
		if calls != 1 {
			t.Errorf("calls = %d, want 1", calls)
		}
	})

	t.Run("next_idempotent_after_best_effort_fallback", func(t *testing.T) {
		var mu sync.Mutex
		calls := 0
		tok := testContToken("fallback-idem")
		p, closeSrv := newTestServerProvider(t, func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			calls++
			n := calls
			mu.Unlock()
			if n == 1 {
				writeSSEChunks(w, map[string]any{
					"candidates": []any{map[string]any{
						"content":           map[string]any{"role": "model", "parts": []any{map[string]any{"thought": true, "text": "thinking"}}},
						"finishReason":      "MAX_TOKENS",
						"finishMessage":     "capped",
						"continuationToken": tok,
					}},
					"usageMetadata": map[string]any{
						"promptTokenCount":     10,
						"candidatesTokenCount": 0,
						"thoughtsTokenCount":   100,
						"totalTokenCount":      110,
					},
				})
				return
			}
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"code":400,"message":"rejected"}}`))
		}, 100)
		defer closeSrv()

		st, err := p.Stream(t.Context(), llm.Request{
			Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}},
		})
		if err != nil {
			t.Fatalf("Stream: %v", err)
		}
		for st.Next() {
		}
		// Calling Next() again after termination must be idempotent and never issue another hop.
		if st.Next() {
			t.Fatal("expected Next() == false on repeated call after termination")
		}
		if calls != 2 {
			t.Errorf("calls = %d, want 2 (no duplicate hop after termination)", calls)
		}
	})

	t.Run("max_tokens_fallback_at_hop_limit_and_clear_stale_finish_msg", func(t *testing.T) {
		acc := &respAcc{}
		acc.add(&genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{{
				FinishReason:      genai.FinishReasonMaxTokens,
				FinishMessage:     "capped on hop 1",
				ContinuationToken: []byte("tok"),
			}},
		})
		// At maxContinuationHops, MAX_TOKENS should fall back cleanly instead of returning an error.
		act, err := nextContinuationAction(acc, 1024, 1024, maxContinuationHops, 0)
		if err != nil || act.follow {
			t.Fatalf("got (%+v, %v), want (no-follow, nil)", act, err)
		}
		// Subsequent clean STOP with empty FinishMessage must clear stale finishMsg.
		acc.beginNextHop()
		acc.add(&genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{{
				FinishReason: genai.FinishReasonStop,
			}},
		})
		if acc.finishMsg != "" {
			t.Errorf("finishMsg = %q, want empty after clean STOP hop", acc.finishMsg)
		}
	})
}

// TestContinuation_ThoughtSignatures pins thought-signature preservation across
// continuation hops so a future refactor of respAcc.beginNextHop does not clear
// textSig along with per-hop state.
//
// Note on single textSig overwrite: in standard single-thought-block multi-hop
// turns, Gemini emits at most one text thoughtSignature (on the first hop that
// emits visible text; later text hops emit none, and later tool calls carry
// their own per-call signatures). If a later hop ever opened a second mid-text
// thought block with no tool call, respAcc would overwrite gemini.text_sig_b64
// with the later signature, which loses that earlier reasoning on replay rather
// than causing a hard error.
func TestContinuation_ThoughtSignatures(t *testing.T) {
	zeroRetryDelay(t)

	t.Run("streaming_empty_text_sig_on_hop_1_survives_unsigned_hop_2", func(t *testing.T) {
		sig1Raw := []byte("hop1-text-sig")
		sig1B64 := base64.StdEncoding.EncodeToString(sig1Raw)
		tok1 := testContToken("sig-hop-1")

		var mu sync.Mutex
		calls := 0
		p, closeSrv := newTestServerProvider(t, func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			idx := calls
			calls++
			mu.Unlock()

			switch idx {
			case 0:
				writeSSEChunks(w,
					map[string]any{
						"candidates": []any{map[string]any{
							"content": map[string]any{
								"role":  "model",
								"parts": []any{map[string]any{"thought": true, "text": "thinking..."}},
							},
						}},
					},
					map[string]any{
						"candidates": []any{map[string]any{
							"content": map[string]any{
								"role":  "model",
								"parts": []any{map[string]any{"text": "First segment "}},
							},
						}},
					},
					map[string]any{
						"candidates": []any{map[string]any{
							"content": map[string]any{
								"role":  "model",
								"parts": []any{map[string]any{"text": "", "thoughtSignature": sig1B64}},
							},
							"finishReason":      "CONTINUATION",
							"continuationToken": tok1,
						}},
					},
				)
			case 1:
				writeSSEChunks(w, map[string]any{
					"candidates": []any{map[string]any{
						"content": map[string]any{
							"role":  "model",
							"parts": []any{map[string]any{"text": "second segment."}},
						},
						"finishReason": "STOP",
					}},
				})
			default:
				t.Errorf("unexpected extra hop %d", idx)
				w.WriteHeader(http.StatusInternalServerError)
			}
		}, 1048576)
		defer closeSrv()

		st, err := p.Stream(t.Context(), llm.Request{
			Messages: []llm.Message{{Role: llm.RoleUser, Content: "long answer"}},
		})
		if err != nil {
			t.Fatalf("Stream: %v", err)
		}
		defer st.Close()
		for st.Next() {
		}
		if err := st.Err(); err != nil {
			t.Fatalf("st.Err: %v", err)
		}
		if calls != 2 {
			t.Fatalf("calls = %d, want 2", calls)
		}

		resp := st.Response()
		if resp.Content != "First segment second segment." {
			t.Errorf("Content = %q, want %q", resp.Content, "First segment second segment.")
		}
		if resp.Thoughts != "thinking..." {
			t.Errorf("Thoughts = %q, want %q", resp.Thoughts, "thinking...")
		}
		if got := decodeTextSig(resp.ProviderExtra); got != sig1B64 {
			t.Errorf("ProviderExtra[%q] = %q, want %q", textSigKey, got, sig1B64)
		}
		if sigs := decodeSigs(resp.ProviderExtra); len(sigs) != 0 {
			t.Errorf("ProviderExtra[%q] = %v, want empty", sigKey, sigs)
		}

		// Pin next-turn replay: stitched text carries sig_1 on its single model Part.
		contents, err := convertMessages([]llm.Message{
			{Role: llm.RoleUser, Content: "long answer"},
			{Role: llm.RoleAssistant, Content: resp.Content, ProviderExtra: resp.ProviderExtra},
			{Role: llm.RoleUser, Content: "follow-up"},
		})
		if err != nil {
			t.Fatalf("convertMessages: %v", err)
		}
		if len(contents) != 3 || len(contents[1].Parts) != 1 {
			t.Fatalf("replayed model turn parts = %+v, want 1 text part", contents)
		}
		p0 := contents[1].Parts[0]
		if p0.Text != "First segment second segment." || !bytes.Equal(p0.ThoughtSignature, sig1Raw) {
			t.Errorf("replayed part = (text=%q, sig=%q), want (%q, %q)", p0.Text, p0.ThoughtSignature, "First segment second segment.", sig1Raw)
		}
	})

	t.Run("hop_1_text_sig_and_hop_2_function_call_sig_both_preserved", func(t *testing.T) {
		sig1Raw := []byte("hop1-text-sig")
		sig1B64 := base64.StdEncoding.EncodeToString(sig1Raw)
		fcSigRaw := []byte("hop2-fc-sig")
		fcSigB64 := base64.StdEncoding.EncodeToString(fcSigRaw)
		tok1 := testContToken("fc-hop-1")

		var mu sync.Mutex
		calls := 0
		p, closeSrv := newTestServerProvider(t, func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			idx := calls
			calls++
			mu.Unlock()

			switch idx {
			case 0:
				writeSSEChunks(w, map[string]any{
					"candidates": []any{map[string]any{
						"content": map[string]any{
							"role":  "model",
							"parts": []any{map[string]any{"text": "Checking files...", "thoughtSignature": sig1B64}},
						},
						"finishReason":      "CONTINUATION",
						"continuationToken": tok1,
					}},
				})
			case 1:
				writeSSEChunks(w, map[string]any{
					"candidates": []any{map[string]any{
						"content": map[string]any{
							"role": "model",
							"parts": []any{map[string]any{
								"functionCall":     map[string]any{"id": "fc_1", "name": "bash", "args": map[string]any{"command": "ls"}},
								"thoughtSignature": fcSigB64,
							}},
						},
						"finishReason": "STOP",
					}},
				})
			default:
				t.Errorf("unexpected extra hop %d", idx)
				w.WriteHeader(http.StatusInternalServerError)
			}
		}, 1048576)
		defer closeSrv()

		st, err := p.Stream(t.Context(), llm.Request{
			Messages: []llm.Message{{Role: llm.RoleUser, Content: "inspect repo"}},
		})
		if err != nil {
			t.Fatalf("Stream: %v", err)
		}
		defer st.Close()
		for st.Next() {
		}
		if err := st.Err(); err != nil {
			t.Fatalf("st.Err: %v", err)
		}
		if calls != 2 {
			t.Fatalf("calls = %d, want 2", calls)
		}

		resp := st.Response()
		if resp.Content != "Checking files..." {
			t.Errorf("Content = %q, want %q", resp.Content, "Checking files...")
		}
		if got := decodeTextSig(resp.ProviderExtra); got != sig1B64 {
			t.Errorf("ProviderExtra[%q] = %q, want %q", textSigKey, got, sig1B64)
		}
		if len(resp.ToolCalls) != 1 || resp.ToolCalls[0].ID != "fc_1" || resp.ToolCalls[0].Name != "bash" {
			t.Fatalf("ToolCalls = %+v, want 1 bash call (fc_1)", resp.ToolCalls)
		}
		if sigs := decodeSigs(resp.ProviderExtra); len(sigs) != 1 || sigs[0] != fcSigB64 {
			t.Errorf("ProviderExtra[%q] = %v, want [%q]", sigKey, sigs, fcSigB64)
		}

		// Pin tool-result replay: text part keeps sig_1 and functionCall keeps fcSig.
		contents, err := convertMessages([]llm.Message{
			{Role: llm.RoleUser, Content: "inspect repo"},
			{Role: llm.RoleAssistant, Content: resp.Content, ToolCalls: resp.ToolCalls, ProviderExtra: resp.ProviderExtra},
			{Role: llm.RoleToolResult, ToolCallID: "fc_1", Content: "main.go"},
		})
		if err != nil {
			t.Fatalf("convertMessages: %v", err)
		}
		if len(contents) != 3 || len(contents[1].Parts) != 2 {
			t.Fatalf("replayed model turn parts = %+v, want 2 parts (text + functionCall)", contents)
		}
		textPart := contents[1].Parts[0]
		if textPart.Text != "Checking files..." || !bytes.Equal(textPart.ThoughtSignature, sig1Raw) {
			t.Errorf("text part = (text=%q, sig=%q), want (%q, %q)", textPart.Text, textPart.ThoughtSignature, "Checking files...", sig1Raw)
		}
		fcPart := contents[1].Parts[1]
		if fcPart.FunctionCall == nil || fcPart.FunctionCall.ID != "fc_1" || !bytes.Equal(fcPart.ThoughtSignature, fcSigRaw) {
			t.Errorf("fc part = (fc=%+v, sig=%q), want (id=fc_1, sig=%q)", fcPart.FunctionCall, fcPart.ThoughtSignature, fcSigRaw)
		}
	})
}
