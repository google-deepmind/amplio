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

package openai

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"amplio/internal/llm"
)

// chatChunk is one streamed frame. Everything is optional: real servers send
// frames with no choices (a usage-only tail), no delta, or no finish_reason.
type chatChunk struct {
	Choices []struct {
		FinishReason string `json:"finish_reason"`
		Delta        struct {
			Content   content        `json:"content"`
			ToolCalls []respToolCall `json:"tool_calls"`
			reasoningFields
			Extra        map[string]json.RawMessage `json:"provider_specific_fields"`
			ExtraContent map[string]json.RawMessage `json:"extra_content"`
		} `json:"delta"`
	} `json:"choices"`
	Usage *apiUsage `json:"usage"`
}

// accumulator folds streamed frames into a final response.
//
// The two dialects observed in the wild differ sharply here, and both must work:
//
//   - "OpenAI-style": id + function.name arrive ONLY in the first delta for a
//     given index, arguments are then split across frames at arbitrary byte
//     boundaries — mid-JSON-token, even mid-word ({"city": "P + aris"}) — and
//     empty-string argument deltas are interleaved.
//   - "whole-call": the entire call, arguments included, arrives in one delta.
//
// Hence: never parse a delta's arguments as JSON (only the concatenation is
// valid), and key state by `index` rather than by arrival order.
type accumulator struct {
	text     strings.Builder
	thoughts strings.Builder
	// byIndex maps a tool call's stream index to its current slot in `calls`.
	// byID disambiguates compatibility servers that reuse an index for distinct
	// parallel calls. `index` is optional in the wire format; absent means 0.
	byIndex      map[int]int
	byID         map[string]int
	calls        []llm.ToolCall
	args         []*strings.Builder
	callExtras   []toolCallExtraFields
	stop         string
	usage        llm.Usage
	hasUsage     bool
	extra        map[string]json.RawMessage
	extraContent map[string]json.RawMessage
	captureExt   bool
}

func newAccumulator(captureExtras bool) *accumulator {
	return &accumulator{
		byIndex:    map[int]int{},
		byID:       map[string]int{},
		captureExt: captureExtras,
	}
}

// add folds one frame in and reports the incremental events it produced (for
// the live UI stream).
func (a *accumulator) add(c *chatChunk) []llm.StreamEvent {
	var events []llm.StreamEvent
	if c.Usage != nil {
		a.usage = c.Usage.to()
		a.hasUsage = true
	}
	for _, ch := range c.Choices {
		if ch.FinishReason != "" {
			a.stop = ch.FinishReason
		}
		d := ch.Delta
		if d.Content.text != "" {
			a.text.WriteString(d.Content.text)
			events = append(events, llm.StreamEvent{DeltaText: d.Content.text})
		}
		if r := d.text(); r != "" {
			a.thoughts.WriteString(r)
			events = append(events, llm.StreamEvent{DeltaThoughts: r})
		}
		if a.captureExt && len(d.Extra) > 0 {
			if a.extra == nil {
				a.extra = map[string]json.RawMessage{}
			}
			for k, v := range d.Extra {
				a.extra[k] = v
			}
		}
		if a.captureExt && len(d.ExtraContent) > 0 {
			if a.extraContent == nil {
				a.extraContent = map[string]json.RawMessage{}
			}
			for k, v := range d.ExtraContent {
				a.extraContent[k] = v
			}
		}
		for _, tc := range d.ToolCalls {
			events = append(events, a.addToolCall(tc)...)
		}
	}
	return events
}

func (a *accumulator) addToolCall(tc respToolCall) []llm.StreamEvent {
	idx := 0
	if tc.Index != nil {
		idx = *tc.Index
	}
	slot, seen := a.byIndex[idx]
	if tc.ID != "" {
		if idSlot, ok := a.byID[tc.ID]; ok {
			// A stable server ID wins over a bad/reused index.
			slot, seen = idSlot, true
			a.byIndex[idx] = slot
		} else if seen {
			// A different stable ID at the same raw index is a distinct call.
			// Only IDs registered in byID are known to be server-provided;
			// synthesized fallback IDs must not split a late-ID continuation.
			if existing := a.calls[slot].ID; existing != "" {
				if existingSlot, ok := a.byID[existing]; ok && existingSlot == slot {
					seen = false
				}
			}
		}
	}
	if !seen {
		slot = len(a.calls)
		a.byIndex[idx] = slot
		a.calls = append(a.calls, llm.ToolCall{ID: toolCallID(tc.ID, idx), Name: tc.Function.Name})
		a.args = append(a.args, &strings.Builder{})
		a.callExtras = append(a.callExtras, toolCallExtraFields{})
	}
	if tc.ID != "" {
		a.calls[slot].ID = tc.ID
		a.byID[tc.ID] = slot
	}
	// A later frame may still be the one carrying id/name (servers vary on
	// whether the first frame for an index has them), so fill any gap.
	if a.calls[slot].Name == "" && tc.Function.Name != "" {
		a.calls[slot].Name = tc.Function.Name
	}
	if tc.ID != "" {
		a.calls[slot].ID = tc.ID
		a.byID[tc.ID] = slot
	}
	if a.captureExt {
		a.callExtras[slot].merge(tc)
	}

	var events []llm.StreamEvent
	if !seen {
		events = append(events, llm.StreamEvent{
			ToolCallStart: &llm.ToolCallStart{ID: a.calls[slot].ID, Name: a.calls[slot].Name},
		})
	}
	if frag := tc.Function.Arguments; frag != "" {
		a.args[slot].WriteString(frag)
		events = append(events, llm.StreamEvent{
			ToolCallDelta: &llm.ToolCallDelta{ID: a.calls[slot].ID, ArgumentsDelta: frag},
		})
	}
	return events
}

func (a *accumulator) response() *llm.Response {
	out := &llm.Response{
		Content:    a.text.String(),
		Thoughts:   a.thoughts.String(),
		StopReason: a.stop,
		Usage:      a.usage,
	}
	for i := range a.calls {
		c := a.calls[i]
		c.Arguments = a.args[i].String()
		out.ToolCalls = append(out.ToolCalls, c)
	}
	extra := map[string]any{}
	if len(a.extra) > 0 {
		if blob, err := json.Marshal(a.extra); err == nil {
			extra[providerSpecificFieldsKey] = string(blob)
		}
	}
	if len(a.extraContent) > 0 {
		if blob, err := json.Marshal(a.extraContent); err == nil {
			extra[messageExtraContentKey] = string(blob)
		}
	}
	if a.captureExt {
		hasAny := false
		for _, fields := range a.callExtras {
			if !fields.empty() {
				hasAny = true
				break
			}
		}
		if hasAny {
			if blob, err := json.Marshal(a.callExtras); err == nil {
				extra[toolCallExtraFieldsKey] = string(blob)
			}
		}
	}
	if len(extra) > 0 {
		out.ProviderExtra = extra
	}
	return out
}

// --- SSE -------------------------------------------------------------------

// sseReader yields the payload of each SSE event, skipping comment keep-alives
// (": ping") and any field other than data (event:, id:, retry:). It stops at
// the [DONE] sentinel — whose absence is also fine, since EOF ends the stream.
//
// An event is its data: lines joined with newlines. It ends at a blank line, at
// EOF, or as soon as the lines held so far are complete JSON: a server that omits
// the blank line still gets one event per line, while a payload split across
// lines is decoded whole.
type sseReader struct {
	sc   *bufio.Scanner
	data []string // data lines of the event being read
	done bool
}

func newSSEReader(r io.Reader) *sseReader {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), sseMaxLine)
	return &sseReader{sc: sc}
}

// next returns the next event's payload, or ok=false at end of stream. A
// truncated event fails to decode in the frame parser and is dropped there.
func (s *sseReader) next() (payload string, ok bool) {
	for !s.done && s.sc.Scan() {
		line := strings.TrimRight(s.sc.Text(), "\r")
		switch {
		case line == "": // blank line ends the event
			if p, ok := s.take(); ok {
				return p, true
			}
		case strings.HasPrefix(line, ":"):
			// comment keep-alive
		default:
			v, found := strings.CutPrefix(line, "data:")
			if !found {
				continue // event:/id:/retry: — nothing we need
			}
			v = strings.TrimPrefix(v, " ")
			// A line that is complete on its own, or the sentinel, starts a new
			// event: it cannot continue a split payload. Pending lines are
			// dispatched first (a malformed one is dropped by the frame parser).
			if len(s.data) > 0 && (json.Valid([]byte(v)) || v == "[DONE]" || json.Valid([]byte(strings.Join(s.data, "\n")))) {
				prev := s.data
				s.data = []string{v}
				if p, ok := s.dispatch(prev); ok {
					return p, true
				}
				if s.done {
					return "", false
				}
				continue
			}
			s.data = append(s.data, v)
		}
		if s.done {
			return "", false
		}
	}
	if p, ok := s.take(); ok { // EOF ends an unterminated event
		return p, true
	}
	s.done = true
	return "", false
}

// take dispatches the pending event and clears it.
func (s *sseReader) take() (string, bool) {
	data := s.data
	s.data = nil
	return s.dispatch(data)
}

// dispatch returns an event's joined payload. The [DONE] sentinel ends the stream.
func (s *sseReader) dispatch(data []string) (string, bool) {
	if len(data) == 0 {
		return "", false
	}
	payload := strings.TrimSpace(strings.Join(data, "\n"))
	switch payload {
	case "":
		return "", false
	case "[DONE]":
		s.done = true
		return "", false
	}
	return payload, true
}

func (s *sseReader) err() error { return s.sc.Err() }

// stream implements llm.Stream over an SSE body.
type stream struct {
	body    io.ReadCloser
	sse     *sseReader
	acc     *accumulator
	pending []llm.StreamEvent // events decoded from one frame, not yet handed out
	cur     llm.StreamEvent
	err     error
}

// checkSSE rejects a reply that is not an event stream. A server that ignores
// stream:true and answers with JSON would otherwise look like an empty stream.
func checkSSE(resp *http.Response) error {
	ct := resp.Header.Get("content-type")
	if ct == "" || strings.Contains(ct, "event-stream") {
		return nil
	}
	defer resp.Body.Close()
	snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<10))
	return fmt.Errorf("openai stream: server replied %s, not an SSE stream: %s", ct, strings.TrimSpace(string(snippet)))
}

func (p *provider) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	resp, err := p.post(ctx, p.buildBody(req, true))
	if err != nil {
		return nil, err
	}
	if err := checkSSE(resp); err != nil {
		return nil, err
	}
	return &stream{
		body: resp.Body,
		sse:  newSSEReader(resp.Body),
		acc:  newAccumulator(p.captureExtras),
	}, nil
}

func (s *stream) Next() bool {
	for {
		if len(s.pending) > 0 {
			s.cur, s.pending = s.pending[0], s.pending[1:]
			return true
		}
		payload, ok := s.sse.next()
		if !ok {
			s.err = s.sse.err()
			return false
		}
		var c chatChunk
		if err := json.Unmarshal([]byte(payload), &c); err != nil {
			// One malformed frame must not kill a long turn: skip it. (Seen from
			// proxies that inject their own status frames mid-stream.)
			continue
		}
		s.pending = s.acc.add(&c)
	}
}

func (s *stream) Event() llm.StreamEvent  { return s.cur }
func (s *stream) Response() *llm.Response { return s.acc.response() }
func (s *stream) Err() error              { return s.err }
func (s *stream) Close() {
	// Drain briefly so the connection can be reused, then close regardless.
	_, _ = io.Copy(io.Discard, io.LimitReader(s.body, 4<<10))
	_ = s.body.Close()
}

var _ llm.Stream = (*stream)(nil)
