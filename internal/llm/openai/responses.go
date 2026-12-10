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
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"amplio/internal/llm"
)

// ResponsesClientArgs are the client-block arguments of openai-responses.
var ResponsesClientArgs = map[string]bool{
	"base_url":    true,
	"api_key_env": true,
	"profile":     true,
	"webp":        true,
	"tool_strict": true,
}

const (
	responsesChainKey    = "openai.responses_chain"
	responsesRefusedCode = "invalid_encrypted_content"
)

var errResponsesStreamEnded = errors.New("openai responses stream ended before terminal response event")

// responsesProvider is stateless: every request is encoded from the history it
// is given. Every call streams; Call collects the terminal response.
type responsesProvider struct {
	model      string
	wireModel  string // the model as sent; an extra "model" argument overrides it
	maxTokens  int
	url        string
	endpoint   string // url without credentials; stored in replay records
	apiKey     string
	apiKeyEnv  string
	http       *http.Client
	extra      map[string]any
	hosted     bool
	webp       bool
	toolStrict bool
}

// NewResponses builds a provider targeting the native Responses endpoint.
func NewResponses(model string, maxTokens int, clientArgs, args url.Values) (llm.Provider, error) {
	base := strings.TrimRight(cmp.Or(clientArgs.Get("base_url"), os.Getenv("OPENAI_BASE_URL"), defaultBaseURL), "/")
	endpoint, err := url.Parse(base + "/responses")
	if err != nil {
		return nil, err
	}
	profile := cmp.Or(clientArgs.Get("profile"), map[bool]string{true: "openai", false: "generic"}[base == defaultBaseURL])
	if _, ok := profiles[profile]; !ok {
		return nil, fmt.Errorf("unknown profile %q; known: %s", profile, strings.Join(slices.Sorted(maps.Keys(profiles)), ", "))
	}
	hosted := profile == "openai"
	webp, err := llm.WebPArg(clientArgs, hosted || profile == "vllm")
	if err != nil {
		return nil, err
	}
	extra, err := expandArgs(args)
	if err != nil {
		return nil, err
	}
	if err := prepareResponsesArgs(extra); err != nil {
		return nil, err
	}
	toolStrict := false
	if s := clientArgs.Get("tool_strict"); s != "" {
		if toolStrict, err = strconv.ParseBool(s); err != nil {
			return nil, fmt.Errorf("tool_strict=%q: %w", s, err)
		}
	}

	// Encrypted reasoning is bound to the key's organization, so replay is
	// scoped to the endpoint, the model and the key variable name. No key value
	// is stored.
	endpoint.User, endpoint.Fragment, endpoint.RawFragment = nil, "", ""
	wireModel := model
	if override, ok := extra["model"].(string); ok {
		wireModel = override
	}
	apiKeyEnv := clientArgs.Get("api_key_env")
	return &responsesProvider{
		model:      model,
		wireModel:  wireModel,
		maxTokens:  maxTokens,
		url:        base + "/responses",
		endpoint:   endpoint.String(),
		apiKey:     os.Getenv(cmp.Or(apiKeyEnv, "OPENAI_API_KEY")),
		apiKeyEnv:  apiKeyEnv,
		http:       &http.Client{Timeout: requestTimeout},
		extra:      extra,
		hosted:     hosted,
		webp:       webp,
		toolStrict: toolStrict,
	}, nil
}

// prepareResponsesArgs rejects query arguments that the provider manages or
// that would make the exchange stateful or corrupt the request.
func prepareResponsesArgs(extra map[string]any) error {
	for _, option := range []struct{ key, reason string }{
		{"input", "managed by the provider"},
		{"previous_response_id", "managed by the provider"},
		{"conversation", "incompatible with stateless replay"},
		{"strict", "use tool_strict in the client block"},
		{"stream", "managed by the provider"},
		{"max_output_tokens", "use max_tokens in the client block"},
	} {
		if _, ok := extra[option.key]; ok {
			return fmt.Errorf("openai responses: %s is %s", option.key, option.reason)
		}
	}
	if v, ok := extra["background"]; ok && v != false {
		return fmt.Errorf("openai responses: background execution is unsupported")
	}
	if v, ok := extra["store"]; ok && v != false {
		return fmt.Errorf("openai responses: store requires the boolean false")
	}
	delete(extra, "store")
	return nil
}

func (p *responsesProvider) ModelID() string { return p.model }
func (p *responsesProvider) MaxTokens() int  { return p.maxTokens }

func (p *responsesProvider) requestOptions(req llm.Request) map[string]any {
	limit := cmp.Or(req.MaxTokens, p.maxTokens)
	body := map[string]any{"model": p.wireModel, "stream": true, "store": false}
	if limit > 0 {
		body["max_output_tokens"] = limit
	}
	if req.SystemPrompt != "" {
		body["instructions"] = req.SystemPrompt
	}
	if req.Temperature != nil {
		body["temperature"] = *req.Temperature
	}
	if len(req.Tools) != 0 {
		body["tools"] = convertResponsesTools(req.Tools, p.toolStrict)
	}
	if p.hosted && req.SessionID != "" {
		body["prompt_cache_key"] = req.SessionID
	}
	maps.Copy(body, p.extra)
	if req.DisableToolCalls && body["tools"] != nil {
		body["tool_choice"] = "none"
	}
	return body
}

func convertResponsesTools(tools []llm.ToolDef, strict bool) []any {
	out := make([]any, 0, len(tools))
	for _, t := range tools {
		fn := map[string]any{"type": "function", "name": t.Name, "strict": strict}
		if t.Description != "" {
			fn["description"] = t.Description
		}
		if len(t.Schema) != 0 {
			fn["parameters"] = json.RawMessage(t.Schema)
		}
		out = append(out, fn)
	}
	return out
}

// responsesRecord is the replay state of one assistant message. It is written
// for turns that carry reasoning, and for the turn a refusal fallback produced.
// Stored values reload as JSON maps, so every use goes through JSON.
type responsesRecord struct {
	Endpoint      string            `json:"endpoint"`
	Model         string            `json:"model"`
	APIKeyEnv     string            `json:"api_key_env"`
	SuppressPrior bool              `json:"suppress_prior,omitempty"`
	ReasoningOnly bool              `json:"reasoning_only,omitempty"`
	Reasoning     []json.RawMessage `json:"reasoning_items,omitempty"`
}

// recordOf decodes an assistant message's record. A value that does not decode
// is treated as no record, so the message replays from its plain fields.
func recordOf(m llm.Message) (rec responsesRecord, ok bool) {
	stored, has := m.ProviderExtra[responsesChainKey]
	if !has {
		return rec, false
	}
	data, err := json.Marshal(stored)
	return rec, err == nil && json.Unmarshal(data, &rec) == nil
}

func responsesContent(text string, attachments []llm.Attachment) any {
	if len(attachments) == 0 {
		return text
	}
	parts := make([]any, 0, 1+len(attachments))
	if text != "" {
		parts = append(parts, map[string]any{"type": "input_text", "text": text})
	}
	for _, a := range attachments {
		parts = append(parts, map[string]any{
			"type":      "input_image",
			"image_url": "data:" + a.MimeType + ";base64," + a.Base64Data,
			"detail":    "auto",
		})
	}
	return parts
}

// appendLocal encodes one message from its plain fields.
func (p *responsesProvider) appendLocal(input []any, m llm.Message) ([]any, error) {
	if !p.webp && len(m.Attachments) != 0 {
		m = llm.WithoutWebP([]llm.Message{m})[0]
	}
	switch m.Role {
	case llm.RoleSystem:
		input = append(input, map[string]any{"type": "message", "role": m.Role, "content": m.Content})

	case llm.RoleUser:
		input = append(input, map[string]any{"type": "message", "role": m.Role, "content": responsesContent(m.Content, m.Attachments)})

	case llm.RoleAssistant:
		if m.Content != "" || len(m.ToolCalls) == 0 {
			input = append(input, map[string]any{"type": "message", "role": m.Role, "content": m.Content})
		}
		for _, tc := range m.ToolCalls {
			if tc.ID == "" {
				return nil, fmt.Errorf("openai responses: historical tool call %q is missing call_id", tc.Name)
			}
			args := tc.Arguments
			if strings.TrimSpace(args) == "" {
				args = "{}"
			}
			input = append(input, map[string]any{"type": "function_call", "call_id": tc.ID, "name": tc.Name, "arguments": args})
		}

	case llm.RoleToolResult:
		if m.ToolCallID == "" {
			return nil, fmt.Errorf("openai responses: tool result is missing call_id")
		}
		var output any = m.Content
		if p.hosted {
			output = responsesContent(m.Content, m.Attachments)
		}
		input = append(input, map[string]any{"type": "function_call_output", "call_id": m.ToolCallID, "output": output})
		if !p.hosted && len(m.Attachments) != 0 {
			input = append(input, map[string]any{"type": "message", "role": llm.RoleUser, "content": responsesContent("", m.Attachments)})
		}
	}
	return input, nil
}

// prepare encodes the request. Reasoning is replayed only from records at or
// after the last refusal tombstone, and only when the record matches this
// provider. With local set (the refusal resend), no record is used.
// It reports whether any stored reasoning was included.
func (p *responsesProvider) prepare(req llm.Request, local bool) (map[string]any, bool, error) {
	options := p.requestOptions(req)
	start := 0
	for i, m := range req.Messages {
		if rec, ok := recordOf(m); ok && m.Role == llm.RoleAssistant && rec.SuppressPrior {
			start = i
		}
	}
	if local {
		start = len(req.Messages)
	}
	input := make([]any, 0, len(req.Messages))
	var retained bool
	var err error
	for i, m := range req.Messages {
		rec, ok := recordOf(m)
		if ok && m.Role == llm.RoleAssistant && i >= start && rec.Endpoint == p.endpoint && rec.Model == p.wireModel && rec.APIKeyEnv == p.apiKeyEnv {
			for _, item := range rec.Reasoning {
				input = append(input, item)
				retained = true
			}
		}
		// A reasoning-only turn is its reasoning items; with no text or calls,
		// it contributes no message of its own, whether or not its record is used.
		if ok && m.Role == llm.RoleAssistant && rec.ReasoningOnly && m.Content == "" && len(m.ToolCalls) == 0 {
			continue
		}
		if input, err = p.appendLocal(input, m); err != nil {
			return nil, false, err
		}
	}
	options["input"] = input
	return options, retained, nil
}

// responseError is a failed response or a stream error event.
type responseError struct {
	status  string
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *responseError) Error() string {
	msg := "openai responses failed (status=" + e.status + ", code=" + e.Code + ")"
	if e.Message != "" {
		msg += ": " + e.Message
	}
	return msg
}

// rawJSONScalar renders a JSON scalar as text: strings unquoted, absent or
// null as empty. Shared with httpError for non-string error codes.
func rawJSONScalar(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	if v := strings.TrimSpace(string(raw)); v != "null" {
		return v
	}
	return ""
}

// responsesInvalidEncryptedContent reports a refusal of retained reasoning by
// its structured error code. Message text is never inspected.
func responsesInvalidEncryptedContent(err error) bool {
	var httpErr *httpStatusError
	var failure *responseError
	if errors.As(err, &httpErr) {
		return httpErr.Code == responsesRefusedCode
	}
	return errors.As(err, &failure) && failure.Code == responsesRefusedCode
}

// responsesObject is a terminal response snapshot.
type responsesObject struct {
	Status            string         `json:"status"`
	Error             *responseError `json:"error"`
	IncompleteDetails struct {
		Reason string `json:"reason"`
	} `json:"incomplete_details"`
	Output json.RawMessage `json:"output"`
	Usage  struct {
		InputTokens        int `json:"input_tokens"`
		OutputTokens       int `json:"output_tokens"`
		TotalTokens        int `json:"total_tokens"`
		InputTokensDetails struct {
			CachedTokens int `json:"cached_tokens"`
		} `json:"input_tokens_details"`
	} `json:"usage"`
}

// stopReason maps the terminal snapshot's status. A failed response is an
// error, not a success with partial output.
func (r *responsesObject) stopReason() (string, error) {
	if r.Error != nil {
		r.Error.status = r.Status
		return "", r.Error
	}
	switch r.Status {
	case "completed":
		return r.Status, nil
	case "incomplete":
		return cmp.Or(r.IncompleteDetails.Reason, r.Status), nil
	case "failed":
		return "", &responseError{status: r.Status}
	}
	return "", fmt.Errorf("openai responses: unexpected or non-terminal response status %q", r.Status)
}

type responsesPart struct {
	Type    string `json:"type"`
	Text    string `json:"text"`
	Refusal string `json:"refusal"`
}

// responsesItem is one terminal output item. raw is the item as sent.
type responsesItem struct {
	raw       json.RawMessage
	Type      string          `json:"type"`
	ID        string          `json:"id"`
	CallID    string          `json:"call_id"`
	Name      string          `json:"name"`
	Arguments *string         `json:"arguments"`
	Status    string          `json:"status"`
	Content   []responsesPart `json:"content"`
	Summary   []responsesPart `json:"summary"`
}

// executable reports a function call whose arguments are complete.
func (i responsesItem) executable(responseStatus string) bool {
	return i.Type == "function_call" && (i.Status == "completed" || (i.Status == "" && responseStatus == "completed"))
}

// outputItems decodes the terminal output and checks tool identity: a repeated
// function-call ID or call_id fails the turn, because it cannot be resolved.
// Other repeated IDs are not an error.
func (r *responsesObject) outputItems(status string) ([]responsesItem, error) {
	var raws []json.RawMessage
	if err := json.Unmarshal(r.Output, &raws); err != nil || raws == nil {
		return nil, fmt.Errorf("openai responses: terminal output must be an array")
	}
	items := make([]responsesItem, 0, len(raws))
	ids := map[string]bool{}
	byCall := map[string]responsesItem{} // first function call per call_id
	for _, raw := range raws {
		item := responsesItem{raw: raw}
		if err := json.Unmarshal(raw, &item); err != nil {
			return nil, fmt.Errorf("openai responses decode output item: %w", err)
		}
		if item.Type == "function_call" {
			if item.CallID == "" {
				return nil, fmt.Errorf("function call item %q is missing call_id", item.ID)
			}
			if first, ok := byCall[item.CallID]; ok {
				// An identical repeat is the same call; a conflicting one cannot be resolved.
				if first.Name == item.Name && deref(first.Arguments) == deref(item.Arguments) {
					continue
				}
				return nil, fmt.Errorf("duplicate call_id %q", item.CallID)
			}
			if item.ID != "" && ids[item.ID] {
				return nil, fmt.Errorf("duplicate output item ID %q", item.ID)
			}
			ids[item.ID] = true
			byCall[item.CallID] = item
		}
		items = append(items, item)
	}
	return items, nil
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// withoutResponsesItemID returns a copy of a reasoning item without its ID.
func withoutResponsesItemID(raw json.RawMessage) (json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	delete(fields, "id")
	return json.Marshal(fields)
}

// appendThoughts adds a reasoning item's text. Full reasoning text is preferred;
// summaries are joined with blank lines.
func appendThoughts(b *strings.Builder, item responsesItem) {
	parts, kind := item.Content, "reasoning_text"
	if !slices.ContainsFunc(parts, func(p responsesPart) bool { return p.Type == kind && p.Text != "" }) {
		parts, kind = item.Summary, "summary_text"
	}
	for _, part := range parts {
		if part.Type != kind || part.Text == "" {
			continue
		}
		if kind == "summary_text" && b.Len() != 0 {
			b.WriteString("\n\n")
		}
		b.WriteString(part.Text)
	}
}

// finish turns a terminal snapshot into a response. The snapshot is the only
// source of tool calls and reasoning; streamed deltas were already delivered.
// When suppress is set, the response is a refusal fallback and its record
// marks the earlier reasoning as not to be replayed.
func (p *responsesProvider) finish(r *responsesObject, suppress bool) (*llm.Response, error) {
	stop, err := r.stopReason()
	if err != nil {
		return nil, err
	}
	items, err := r.outputItems(r.Status)
	if err != nil {
		return nil, err
	}
	u := r.Usage
	out := &llm.Response{StopReason: stop, Usage: llm.Usage{
		PromptTokens: u.InputTokens, CompletionTokens: u.OutputTokens, TotalTokens: u.TotalTokens,
		CacheReadTokens: u.InputTokensDetails.CachedTokens,
	}}
	var text, thoughts, refusal strings.Builder
	var reasoning []json.RawMessage
	seen := map[string]bool{}
	msgs := map[string]string{} // first message text per ID
	for _, item := range items {
		switch item.Type {
		case "function_call":
			if item.executable(r.Status) {
				args := ""
				if item.Arguments != nil {
					args = *item.Arguments
				}
				if strings.TrimSpace(args) == "" {
					args = "{}" // the same normalization replay applies
				}
				out.ToolCalls = append(out.ToolCalls, llm.ToolCall{ID: item.CallID, Name: item.Name, Arguments: args})
			}
		case "message":
			var t, r strings.Builder
			for _, part := range item.Content {
				switch part.Type {
				case "output_text":
					t.WriteString(part.Text)
				case "refusal":
					r.WriteString(part.Refusal)
				}
			}
			// A repeat of the first message with this ID and the same text is the
			// provider repeating itself. Different text under a repeated ID still
			// concatenates, as it always has.
			key := t.String() + "\x00" + r.String()
			if item.ID != "" {
				if first, seen := msgs[item.ID]; !seen {
					msgs[item.ID] = key
				} else if first == key {
					continue
				}
			}
			text.WriteString(t.String())
			refusal.WriteString(r.String())
		case "reasoning":
			appendThoughts(&thoughts, item)
			raw := item.raw
			if item.ID != "" && seen[item.ID] {
				// A repeated reasoning ID replays without the ID.
				if raw, err = withoutResponsesItemID(raw); err != nil {
					return nil, err
				}
			}
			if item.ID != "" {
				seen[item.ID] = true
			}
			reasoning = append(reasoning, raw)
		}
	}
	out.Content, out.Thoughts = text.String(), thoughts.String()
	switch {
	case refusal.Len() != 0:
		out.Refusal = &llm.Refusal{Category: "refusal", Explanation: refusal.String()}
	case stop == "content_filter":
		out.Refusal = &llm.Refusal{Category: stop, Explanation: stop}
	}
	if len(reasoning) != 0 || suppress {
		rec := responsesRecord{
			Endpoint: p.endpoint, Model: p.wireModel, APIKeyEnv: p.apiKeyEnv,
			SuppressPrior: suppress, Reasoning: reasoning,
			ReasoningOnly: len(reasoning) != 0 && out.Content == "" && len(out.ToolCalls) == 0,
		}
		out.ProviderExtra = map[string]any{responsesChainKey: rec}
	}
	return out, nil
}

// responsesStream is one exchange. Text and thought deltas are delivered live.
// Tool calls and reasoning are read only from the terminal snapshot.
type responsesStream struct {
	provider  *responsesProvider
	req       llm.Request
	ctx       context.Context
	cancel    context.CancelFunc
	retained  bool           // the current request replays stored reasoning
	published bool           // a delta has reached the caller
	suppress  bool           // a refusal fallback: the response marks earlier reasoning
	retried   bool           // the one in-stream transient resend is spent
	wire      map[string]any // the prepared body, resent as is on a transient error

	body io.ReadCloser
	sse  *sseReader

	cur   llm.StreamEvent
	final *llm.Response
	err   error
}

func (p *responsesProvider) begin(ctx context.Context, req llm.Request) (*responsesStream, error) {
	ctx, cancel := context.WithCancel(ctx)
	s := &responsesStream{provider: p, req: req, ctx: ctx, cancel: cancel}
	err := s.send(false)
	if s.refused(err) {
		err = s.send(true)
	}
	if err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

// refused reports a refusal of retained reasoning that the exchange can
// recover from: nothing was published, and the request replayed reasoning.
// The resend marks the response, so later turns and restarts keep the
// reasoning suppressed.
func (s *responsesStream) refused(err error) bool {
	if err == nil || s.published || !s.retained || !responsesInvalidEncryptedContent(err) {
		return false
	}
	s.suppress = true
	return true
}

// send encodes the request and opens its response. local drops every stored
// record, which is how the refusal resend goes out.
func (s *responsesStream) send(local bool) error {
	body, retained, err := s.provider.prepare(s.req, local)
	if err != nil {
		return err
	}
	s.retained, s.wire = retained, body
	return s.post()
}

// post sends the prepared body and opens its event stream.
func (s *responsesStream) post() error {
	resp, err := postJSON(s.ctx, s.provider.http, s.provider.url, s.provider.apiKey, s.wire)
	if err != nil {
		return err
	}
	if err := checkSSE(resp); err != nil {
		return err
	}
	s.body, s.sse = resp.Body, newSSEReader(resp.Body)
	return nil
}

// responsesTransientCodes are the documented error codes for the conditions
// postJSON retries (HTTP 429 and 5xx). The same condition can arrive in-stream.
var responsesTransientCodes = map[string]bool{
	"rate_limit_exceeded": true, "slow_down": true, "server_error": true, "server_is_overloaded": true,
}

// transient reports a retryable error that arrived before any output, and spends
// the stream's one retry. Once a delta has been published, nothing is resent.
func (s *responsesStream) transient(err error) bool {
	var failure *responseError
	if err == nil || s.published || s.retried || !errors.As(err, &failure) || !responsesTransientCodes[failure.Code] {
		return false
	}
	s.retried = true
	return true
}

// resend waits the first retry delay, then posts the same body again.
func (s *responsesStream) resend() error {
	select {
	case <-s.ctx.Done():
		return s.ctx.Err()
	case <-time.After(retryDelay(1)):
	}
	return s.post()
}

func (s *responsesStream) closeBody() {
	if s.body != nil {
		_ = s.body.Close()
		s.body, s.sse = nil, nil
	}
}

// Close ends the exchange and releases its body.
func (s *responsesStream) Close() {
	s.cancel()
	s.closeBody()
}

// step reads one SSE payload: a live delta, the terminal response, or nothing
// for a payload that carries nothing to publish.
func (s *responsesStream) step() (*llm.StreamEvent, *llm.Response, error) {
	payload, ok := s.sse.next()
	if !ok {
		if err := s.sse.err(); err != nil {
			return nil, nil, fmt.Errorf("openai responses stream read: %w", err)
		}
		return nil, nil, errResponsesStreamEnded
	}
	var frame struct {
		responseError
		Type     string          `json:"type"`
		Delta    string          `json:"delta"`
		Response responsesObject `json:"response"`
		Error    *responseError  `json:"error"`
	}
	if json.Unmarshal([]byte(payload), &frame) != nil {
		return nil, nil, nil
	}
	if frame.Delta != "" {
		switch frame.Type {
		case "response.output_text.delta":
			return &llm.StreamEvent{DeltaText: frame.Delta}, nil, nil
		case "response.reasoning_text.delta", "response.reasoning_summary_text.delta":
			return &llm.StreamEvent{DeltaThoughts: frame.Delta}, nil, nil
		}
	}
	switch frame.Type {
	case "response.completed", "response.incomplete", "response.failed":
		final, err := s.provider.finish(&frame.Response, s.suppress)
		return nil, final, err
	case "error":
		e := frame.Error
		if e == nil {
			e = &frame.responseError
		}
		e.status = "error"
		return nil, nil, e
	}
	return nil, nil, nil
}

func (s *responsesStream) Next() bool {
	s.cur = llm.StreamEvent{}
	for s.final == nil && s.err == nil {
		ev, final, err := s.step()
		if err != nil {
			s.closeBody()
			if s.refused(err) {
				err = s.send(true)
			} else if s.transient(err) {
				err = s.resend()
			}
			if err != nil {
				s.err = err
				s.Close()
				return false
			}
			continue
		}
		if final != nil {
			s.final = final
			s.Close()
			return false
		}
		if ev != nil {
			s.cur = *ev
			s.published = true
			return true
		}
	}
	return false
}

func (s *responsesStream) Event() llm.StreamEvent  { return s.cur }
func (s *responsesStream) Response() *llm.Response { return s.final }
func (s *responsesStream) Err() error              { return s.err }

var _ llm.Stream = (*responsesStream)(nil)

func (p *responsesProvider) Call(ctx context.Context, req llm.Request) (*llm.Response, error) {
	s, err := p.begin(ctx, req)
	if err != nil {
		return nil, err
	}
	defer s.Close()
	for s.Next() {
	}
	return s.final, s.err
}

func (p *responsesProvider) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	s, err := p.begin(ctx, req)
	if err != nil {
		return nil, err
	}
	return s, nil
}
