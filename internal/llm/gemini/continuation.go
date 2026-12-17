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
	"fmt"
	"math"

	"google.golang.org/genai"
)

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

// continuationAction describes whether a finished hop should be followed by
// another request with continuationToken, and with what output budget.
type continuationAction struct {
	follow            bool
	required          bool // true for CONTINUATION (error must fail call); false for MAX_TOKENS (best-effort)
	token             []byte
	nextMaxOutput     int32 // >0 overrides config.MaxOutputTokens on the next hop
	incrementedBudget bool
}

// nextContinuationAction decides whether to resume after a completed hop.
// Vertex AI (v1beta1) ends a segment that reaches its per-response output limit
// (e.g. 65,536 tokens) with CONTINUATION and a continuationToken; resending the
// same request with the token resumes the generation up to maxOutputTokens.
func nextContinuationAction(acc *respAcc, requestedMaxTokens, currentMaxTokens int32, hopsSoFar, budgetHopsSoFar int) (continuationAction, error) {
	token := acc.hopToken
	if len(token) == 0 || acc.hopCandidateCount != 1 {
		return continuationAction{}, nil
	}
	if acc.hopFinish == genai.FinishReasonContinuation {
		if hopsSoFar >= maxContinuationHops {
			return continuationAction{}, errMaxContinuationHops()
		}
		return continuationAction{
			follow:   true,
			required: true,
			token:    token,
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
				token:             token,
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
			token:    token,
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

// cloneConfigForContinuation returns a shallow copy of base for the next
// continuation hop, carrying token and optionally a raised MaxOutputTokens.
func cloneConfigForContinuation(base *genai.GenerateContentConfig, maxOutput int32, token []byte) *genai.GenerateContentConfig {
	cp := *base
	if maxOutput > 0 {
		cp.MaxOutputTokens = maxOutput
	}
	cp.ContinuationToken = token
	return &cp
}
