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
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"sync"

	"google.golang.org/genai"
)

// finishReasonContinuation is the finishReason Gemini models on Vertex AI
// (v1beta1) return when one response segment reaches its per-response token
// limit (e.g. 65,536 tokens) while the generation is still in flight.
// Following the candidate's continuationToken resumes the generation up to
// maxOutputTokens.
const finishReasonContinuation genai.FinishReason = "CONTINUATION"

// maxContinuationHops caps the total HTTP requests in a single continued
// generation so a misbehaving server cannot loop forever. A 1M-token budget
// needs 16 hops at 65K or 32 hops at 32K, so 64 leaves ample headroom.
// A var so unit tests can lower it.
var maxContinuationHops = 64

// maxPinnedBudgetHops caps how many budget-extension hops may follow a
// MAX_TOKENS response (where thinking consumed the caller's explicit
// maxOutputTokens ceiling) so the caller still receives the answer tokens asked
// for, while bounding total requests to 1 + maxPinnedBudgetHops = 4. A var so
// unit tests can override it.
var maxPinnedBudgetHops = 3

var (
	continuationTokenMarker = []byte(`"continuationToken"`)
	finishReasonMarker      = []byte(`"finishReason"`)
)

type continuationCtxKey struct{}

// continuationState rides on the request context between the Call/Stream loop
// and continuationTransport to capture inbound candidates[0].continuationToken
// values without forking google.golang.org/genai (whose v1.68.0 structs do not
// expose the field yet). Outbound tokens are injected via genai's built-in
// HTTPOptions.ExtraBody without touching request bodies in the transport.
type continuationState struct {
	mu        sync.Mutex
	recvToken string
}

func withContinuationState(ctx context.Context) (context.Context, *continuationState) {
	st := &continuationState{}
	return context.WithValue(ctx, continuationCtxKey{}, st), st
}

func continuationStateFromContext(ctx context.Context) *continuationState {
	st, _ := ctx.Value(continuationCtxKey{}).(*continuationState)
	return st
}

func (s *continuationState) observeCandidate(finishReason, tok string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if tok != "" {
		s.recvToken = tok
		return
	}
	// Streaming chunks may carry intermediate checkpoint tokens (with empty
	// finishReason). If a terminal non-CONTINUATION finishReason later arrives
	// without a token on that chunk, discard any earlier checkpoint so we never
	// resume a finished generation from a stale mid-stream checkpoint.
	if finishReason != "" &&
		finishReason != string(genai.FinishReasonUnspecified) &&
		finishReason != string(finishReasonContinuation) {
		s.recvToken = ""
	}
}

func (s *continuationState) recvTokenValue() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	tok := s.recvToken
	s.mu.Unlock()
	return tok
}

// attachContinuationTransport wraps the genai client's underlying HTTP
// transport once at construction time so every GenerateContent and
// GenerateContentStream call captures continuationToken from responses while
// preserving the SDK's ADC auth and quota-project headers.
func attachContinuationTransport(client *genai.Client) {
	if client == nil {
		return
	}
	hc := client.ClientConfig().HTTPClient
	if hc == nil {
		return
	}
	if _, already := hc.Transport.(*continuationTransport); already {
		return
	}
	base := hc.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	hc.Transport = &continuationTransport{base: base}
}

type continuationTransport struct {
	base http.RoundTripper
}

func (t *continuationTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	st := continuationStateFromContext(req.Context())
	if err != nil || st == nil || resp == nil || resp.StatusCode != http.StatusOK || resp.Body == nil {
		return resp, err
	}

	isSSE := strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") ||
		strings.Contains(req.URL.RawQuery, "alt=sse")
	if isSSE {
		resp.Body = &sseTokenSniffer{rc: resp.Body, st: st}
		return resp, nil
	}

	raw, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if readErr != nil {
		return nil, readErr
	}
	observeContinuationPayload(raw, st)
	resp.Body = io.NopCloser(bytes.NewReader(raw))
	return resp, nil
}

type continuationEnvelope struct {
	Candidates []struct {
		FinishReason      string `json:"finishReason"`
		ContinuationToken string `json:"continuationToken"`
	} `json:"candidates"`
}

// observeContinuationPayload inspects a single GenerateContentResponse JSON
// object and updates st when there is exactly one candidate (matching Vertex
// AI's single-candidate continuation semantics).
func observeContinuationPayload(raw []byte, st *continuationState) {
	if !bytes.Contains(raw, continuationTokenMarker) && !bytes.Contains(raw, finishReasonMarker) {
		return
	}
	var env continuationEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return
	}
	if len(env.Candidates) != 1 {
		return
	}
	cand := env.Candidates[0]
	st.observeCandidate(cand.FinishReason, cand.ContinuationToken)
}

// sseTokenSniffer passes every byte of an SSE response straight through to the
// genai SDK without buffering delay while inspecting completed "data: {...}"
// lines for continuationToken / finishReason transitions.
type sseTokenSniffer struct {
	rc      io.ReadCloser
	st      *continuationState
	lineBuf []byte
}

func (s *sseTokenSniffer) Read(p []byte) (int, error) {
	n, err := s.rc.Read(p)
	if n > 0 {
		s.scanBytes(p[:n])
	}
	if err == io.EOF && len(s.lineBuf) > 0 {
		s.inspectLine(s.lineBuf)
		s.lineBuf = nil
	}
	return n, err
}

func (s *sseTokenSniffer) Close() error {
	if len(s.lineBuf) > 0 {
		s.inspectLine(s.lineBuf)
		s.lineBuf = nil
	}
	return s.rc.Close()
}

func (s *sseTokenSniffer) scanBytes(chunk []byte) {
	for len(chunk) > 0 {
		idx := bytes.IndexByte(chunk, '\n')
		if idx < 0 {
			s.lineBuf = append(s.lineBuf, chunk...)
			return
		}
		if len(s.lineBuf) == 0 {
			s.inspectLine(chunk[:idx])
		} else {
			s.lineBuf = append(s.lineBuf, chunk[:idx]...)
			s.inspectLine(s.lineBuf)
			if cap(s.lineBuf) > 1<<20 {
				s.lineBuf = nil
			} else {
				s.lineBuf = s.lineBuf[:0]
			}
		}
		chunk = chunk[idx+1:]
	}
}

func (s *sseTokenSniffer) inspectLine(line []byte) {
	line = bytes.TrimSpace(line)
	if !bytes.HasPrefix(line, []byte("data:")) {
		return
	}
	payload := bytes.TrimSpace(line[len("data:"):])
	observeContinuationPayload(payload, s.st)
}

// continuationAction describes whether a finished hop should be followed by
// another request with continuationToken, and with what output budget.
type continuationAction struct {
	follow            bool
	required          bool // true for CONTINUATION (error must fail call); false for MAX_TOKENS (best-effort)
	token             string
	nextMaxOutput     int32 // >0 overrides config.MaxOutputTokens on the next hop
	incrementedBudget bool
}

// nextContinuationAction decides whether to resume after a completed hop.
func nextContinuationAction(acc *respAcc, recvToken string, requestedMaxTokens, currentMaxTokens int32, hopsSoFar, budgetHopsSoFar int) (continuationAction, error) {
	if recvToken == "" || acc.hopCandidateCount != 1 {
		return continuationAction{}, nil
	}
	if acc.hopFinish == finishReasonContinuation {
		if hopsSoFar >= maxContinuationHops {
			return continuationAction{}, errMaxContinuationHops()
		}
		return continuationAction{
			follow:   true,
			required: true,
			token:    recvToken,
		}, nil
	}
	if acc.hopFinish == genai.FinishReasonMaxTokens {
		if budgetHopsSoFar >= maxPinnedBudgetHops || hopsSoFar >= maxContinuationHops {
			return continuationAction{}, nil
		}
		if requestedMaxTokens <= 0 {
			return continuationAction{
				follow:            true,
				required:          false,
				token:             recvToken,
				incrementedBudget: true,
			}, nil
		}
		totalCand, totalOut, answeredWithoutCount := acc.cumulativeOutputCounts()
		remainingAnswer := int(requestedMaxTokens) - totalCand
		if remainingAnswer <= 0 || answeredWithoutCount {
			return continuationAction{}, nil
		}
		// Thinking spent part of maxOutputTokens, which Vertex accumulates
		// across hops. Raise the ceiling strictly above currentMaxTokens to
		// cover output+thinking spent so far plus the answer tokens still owed,
		// without authorizing more answer tokens than requested.
		floor := int(max(requestedMaxTokens, currentMaxTokens))
		nextCap := totalOut + remainingAnswer
		if nextCap <= floor {
			nextCap = floor + remainingAnswer
		}
		if nextCap > math.MaxInt32 {
			nextCap = math.MaxInt32
		}
		return continuationAction{
			follow:   true,
			required: false,
			token:    recvToken,
			//nolint:gosec // G115: clamped to math.MaxInt32 above.
			nextMaxOutput:     int32(nextCap),
			incrementedBudget: true,
		}, nil
	}
	return continuationAction{}, nil
}

func errMaxContinuationHops() error {
	return fmt.Errorf("gemini: generation did not finish within %d continuation requests", maxContinuationHops)
}

// cloneConfigForContinuation returns a shallow copy of base configured for the
// next continuation hop: setting HTTPOptions.ExtraBody["continuationToken"]
// (handled natively by google.golang.org/genai without copying/rewriting raw
// HTTP request bodies) and optionally raising MaxOutputTokens.
func cloneConfigForContinuation(base *genai.GenerateContentConfig, maxOutput int32, token string) *genai.GenerateContentConfig {
	cp := *base
	if maxOutput > 0 {
		cp.MaxOutputTokens = maxOutput
	}
	if token != "" {
		var ho genai.HTTPOptions
		if base.HTTPOptions != nil {
			ho = *base.HTTPOptions
		}
		extra := make(map[string]any, len(ho.ExtraBody)+1)
		for k, v := range ho.ExtraBody {
			extra[k] = v
		}
		extra["continuationToken"] = token
		ho.ExtraBody = extra
		cp.HTTPOptions = &ho
	}
	return &cp
}
