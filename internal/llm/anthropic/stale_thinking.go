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

package anthropic

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"

	"amplio/internal/llm"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
)

// Anthropic checks that everything before a replayed thinking block is what the
// model saw when it wrote it. When something earlier changed (the system
// prompt, the tools or an earlier message, e.g. after an amplio update), every
// request replaying the block is rejected with a 400, so the session is stuck.
// Recovery is per session and sticky:
//  1. with adaptive thinking, ask the API to drop such blocks itself (the
//     prefix_mismatch_behavior=drop_block beta);
//  2. otherwise, or if the API refuses that, leave out the blocks the rejected
//     request carried: first those of settled turns (before the last user
//     message), then all of them.
//
// Blocks written after recovery are replayed as usual.
//
// https://platform.claude.com/docs/en/build-with-claude/extended-thinking#preserving-thinking-blocks

// staleThinkingPhrase is the part of the 400's message the docs say to match;
// the rest may change.
const staleThinkingPhrase = "The block is bound to a different conversation"

const dropBlockBeta = "thinking-binding-controls-2026-08-01"

// isStaleThinking reports the prefix-mismatch rejection. The status isn't
// checked: an error event mid-stream carries the stream's 200.
func isStaleThinking(err error) bool {
	apiErr, ok := invalidRequest(err)
	return ok && strings.Contains(apiErr.RawJSON(), staleThinkingPhrase)
}

// isDropBlockRefused reports the API rejecting the drop_block setting itself.
func isDropBlockRefused(err error) bool {
	apiErr, ok := invalidRequest(err)
	return ok && (strings.Contains(apiErr.RawJSON(), "block_binding") || strings.Contains(apiErr.RawJSON(), dropBlockBeta))
}

func invalidRequest(err error) (*anthropic.Error, bool) {
	var apiErr *anthropic.Error
	if !errors.As(err, &apiErr) || apiErr.Type() != "invalid_request_error" {
		return nil, false
	}
	return apiErr, true
}

type blockKey [16]byte

func keyOf(block map[string]string) blockKey {
	sum := sha256.Sum256([]byte(block["type"] + "\x00" + block["signature"] + block["data"]))
	return blockKey(sum[:16])
}

// remedy is a snapshot of a session's recovery; its stale set is never mutated.
type remedy struct {
	gen       int // bumped by every escalation
	dropBlock bool
	stale     map[blockKey]struct{}
}

func (r remedy) callOpts() []option.RequestOption {
	if !r.dropBlock {
		return nil
	}
	return []option.RequestOption{
		option.WithHeaderAdd("anthropic-beta", dropBlockBeta),
		option.WithJSONSet("thinking.block_binding.prefix_mismatch_behavior", "drop_block"),
	}
}

// notice tells the user and the agent what changed (see llm.Response.Notice).
func (r remedy) notice() string {
	what := "This session now asks the API to drop such blocks."
	if !r.dropBlock {
		what = fmt.Sprintf("Those blocks (%d so far) are left out of this session's requests from now on.", len(r.stale))
	}
	return "The model API rejected earlier thinking blocks because content before them " +
		"changed (for example the system prompt or tools after an amplio update). " + what +
		" Thinking written from here on is kept, and the conversation itself is unchanged."
}

// strip returns msgs without the stale thinking blocks; msgs is not mutated.
func (r remedy) strip(msgs []llm.Message) []llm.Message {
	if len(r.stale) == 0 {
		return msgs
	}
	out := make([]llm.Message, len(msgs))
	copy(out, msgs)
	for i, m := range msgs {
		blocks := thinkingBlocks(m.ProviderExtra)
		kept := blocks[:0:0]
		for _, b := range blocks {
			if _, gone := r.stale[keyOf(b)]; !gone {
				kept = append(kept, b)
			}
		}
		if len(kept) == len(blocks) {
			continue
		}
		extra := make(map[string]any, len(m.ProviderExtra))
		for k, v := range m.ProviderExtra {
			extra[k] = v
		}
		extra[preserveThinkingKey] = kept
		out[i].ProviderExtra = extra
	}
	return out
}

// thinkingBlocks decodes a turn's preserved blocks (see replayThinkingBlocks).
func thinkingBlocks(extra map[string]any) []map[string]string {
	v, ok := extra[preserveThinkingKey]
	if !ok {
		return nil
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	var items []map[string]string
	if json.Unmarshal(raw, &items) != nil {
		return nil
	}
	return items
}

// recovery is a session's remembered remedy. It only moves forward, so racing
// requests can't undo each other.
type recovery struct {
	mu sync.Mutex
	r  remedy
}

func (rec *recovery) snapshot() remedy {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	return rec.r
}

// recoveryFor returns the session's recovery, or an unrecorded empty one for a
// session that never needed it (see escalate).
func (p *provider) recoveryFor(session string) *recovery {
	if v, ok := p.recoveries.Load(session); ok {
		return v.(*recovery)
	}
	return &recovery{}
}

// escalate picks the next remedy after a request sent with tried failed with
// err, and records it for the session. It returns the recovery to use from now
// on, or false when err isn't ours to handle or nothing is left to try.
func (p *provider) escalate(session string, rec *recovery, tried remedy, msgs []llm.Message, err error) (*recovery, bool) {
	refused := tried.dropBlock && isDropBlockRefused(err)
	if !refused && !isStaleThinking(err) {
		return rec, false
	}
	if session != "" {
		v, _ := p.recoveries.LoadOrStore(session, rec)
		rec = v.(*recovery)
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	r := rec.r
	if r.gen != tried.gen {
		return rec, true // a racing request already moved on: retry with that
	}
	switch {
	case refused:
		p.dropBlockRefused.Store(true)
		r.dropBlock = false
		if r.stale = withBlocks(r.stale, msgs, settledCut(msgs)); len(r.stale) == len(tried.stale) {
			r.stale = withBlocks(r.stale, msgs, len(msgs))
		}
	case p.adaptive && !r.dropBlock && !p.dropBlockRefused.Load():
		r.dropBlock = true
	default:
		n := len(r.stale)
		if r.stale = withBlocks(r.stale, msgs, settledCut(msgs)); len(r.stale) == n {
			r.stale = withBlocks(r.stale, msgs, len(msgs))
		}
		if len(r.stale) == n {
			return rec, false
		}
	}
	r.gen++
	rec.r = r
	slog.Warn("anthropic: thinking blocks rejected, retrying", "model", p.model, "session", session,
		"drop_block", r.dropBlock, "stale_blocks", len(r.stale), "err", err)
	return rec, true
}

// settledCut is the index of the last user message: turns before it are done.
func settledCut(msgs []llm.Message) int {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == llm.RoleUser {
			return i
		}
	}
	return 0
}

// withBlocks returns stale plus the keys of the thinking blocks in msgs[:end],
// as a new map when anything is added.
func withBlocks(stale map[blockKey]struct{}, msgs []llm.Message, end int) map[blockKey]struct{} {
	var out map[blockKey]struct{}
	for _, m := range msgs[:end] {
		for _, b := range thinkingBlocks(m.ProviderExtra) {
			k := keyOf(b)
			if _, ok := stale[k]; ok {
				continue
			}
			if out == nil {
				out = make(map[blockKey]struct{}, len(stale)+1)
				for k := range stale {
					out[k] = struct{}{}
				}
			}
			out[k] = struct{}{}
		}
	}
	if out == nil {
		return stale
	}
	return out
}
