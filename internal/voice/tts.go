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
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	// TTSSampleRate is the raw L16 mono PCM sample rate returned by Vertex AI
	// Gemini TTS streaming endpoints.
	TTSSampleRate = 24000

	// MaxTTSTextBytes bounds a single text-to-speech request (128 KiB Markdown).
	MaxTTSTextBytes = 128 << 10

	// paragraphPauseBytes is 180 ms of silence at 24 kHz mono 16-bit PCM
	// (24000 * 2 * 0.18 = 8640 bytes), inserted between synthesized chunks so
	// paragraph transitions breathe naturally.
	paragraphPauseBytes = 8640

	ttsMaxAttempts = 3

	// briefMaxOutputTokens caps the spoken-brief rewrite. Vertex AI counts
	// thinking tokens toward it and a MAX_TOKENS finish aborts playback, so it
	// leaves wide headroom over a typical brief (~600 tokens); unused headroom
	// isn't billed.
	briefMaxOutputTokens = 8192
)

var (
	reValidVoiceName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	paragraphSilence = make([]byte, paragraphPauseBytes)
)

const briefSystemPrompt = `You convert a technical assistant reply (which may contain Markdown, tables, file paths, and code) into a natural, concise spoken briefing — as if a sharp, warm colleague is explaining the key takeaways out loud so the listener can rest their eyes.

Rules:
- Match the primary language of the input (natural Mandarin Chinese with English technical terms when the input uses Chinese; natural English when English-only).
- Preserve all key conclusions, numbers, trade-offs, and action items accurately.
- Never read out Markdown syntax, URLs, long file paths, or raw code lines — summarize tables, comparisons, and code naturally in conversational sentences.
- Use short, natural spoken paragraphs separated by blank lines.
- Space out hyphenated model or tool names when helpful for clear pronunciation (e.g. "Gemini 3.8 Flash", "build runner").
- Output ONLY the spoken script — no preamble, no headings, no bullet symbols, no stage directions.`

// TTSConfig configures Vertex AI Gemini text-to-speech playback on a Client.
type TTSConfig struct {
	Enabled       bool
	Location      string // defaults to parent Config.Location ("us")
	Model         string // e.g. "gemini-3.8-flash-tts" or "gemini-3.8-flash-lite-tts"
	Voice         string // e.g. "Sulafat", "zh-cn-concierge-1", "zh-cn-techagent-1"
	Style         string // optional speechMetadata.style delivery instruction
	BriefModel    string // optional rewrite model for "brief" mode (e.g. "gemini-3.8-flash"); "" disables brief
	BriefLocation string // defaults to "global"
}

// SpeakRequest holds one text-to-speech synthesis request.
type SpeakRequest struct {
	Text  string // raw Markdown or plain text
	Mode  string // "direct" (default) or "brief"
	Voice string // optional voice override
}

// TTSEnabled reports whether text-to-speech playback is configured.
func (c *Client) TTSEnabled() bool { return c.cfg.TTS.Enabled && c.cfg.TTS.Model != "" }

// TTSBriefEnabled reports whether the conversational "brief" rewrite mode is configured.
func (c *Client) TTSBriefEnabled() bool { return c.TTSEnabled() && c.cfg.TTS.BriefModel != "" }

// TTSVoice returns the default configured TTS voice name.
func (c *Client) TTSVoice() string { return c.cfg.TTS.Voice }

// ValidateVoiceName verifies a client-supplied voice identifier.
func ValidateVoiceName(v string) bool {
	return v == "" || reValidVoiceName.MatchString(v)
}

func (c *Client) ttsStreamURL() string {
	base := c.cfg.BaseURL
	if base == "" {
		base = "https://" + VertexHost(c.cfg.TTS.Location)
	}
	base = strings.TrimRight(base, "/")
	return fmt.Sprintf("%s/v1/projects/%s/locations/%s/publishers/google/models/%s:streamGenerateContent?alt=sse",
		base,
		url.PathEscape(c.cfg.Project),
		url.PathEscape(c.cfg.TTS.Location),
		url.PathEscape(c.cfg.TTS.Model),
	)
}

func (c *Client) briefStreamURL() string {
	base := c.cfg.BaseURL
	if base == "" {
		base = "https://" + VertexHost(c.cfg.TTS.BriefLocation)
	}
	base = strings.TrimRight(base, "/")
	return fmt.Sprintf("%s/v1/projects/%s/locations/%s/publishers/google/models/%s:streamGenerateContent?alt=sse",
		base,
		url.PathEscape(c.cfg.Project),
		url.PathEscape(c.cfg.TTS.BriefLocation),
		url.PathEscape(c.cfg.TTS.BriefModel),
	)
}

type ttsRequestBody struct {
	Contents         []ttsContent `json:"contents"`
	GenerationConfig ttsGenConfig `json:"generationConfig"`
}

type ttsContent struct {
	Role  string    `json:"role"`
	Parts []ttsPart `json:"parts"`
}

type ttsPart struct {
	Text           string          `json:"text"`
	SpeechMetadata *speechMetadata `json:"speechMetadata,omitempty"`
}

type speechMetadata struct {
	Style string `json:"style,omitempty"`
}

type ttsGenConfig struct {
	ResponseModalities []string     `json:"responseModalities"`
	SpeechConfig       speechConfig `json:"speechConfig"`
}

type speechConfig struct {
	VoiceConfig voiceConfig `json:"voiceConfig"`
}

type voiceConfig struct {
	Voice string `json:"voice"`
}

type sseError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Status  string `json:"status"`
}

func sseStreamError(op string, e *sseError) error {
	msg := strings.TrimSpace(e.Message)
	if msg == "" {
		msg = strings.TrimSpace(e.Status)
	}
	if msg == "" {
		msg = "unknown upstream error"
	}
	if e.Code >= 400 && e.Code <= 599 {
		return &apiError{op: op, status: e.Code, body: msg}
	}
	if e.Code > 0 {
		return fmt.Errorf("voice: vertex %s stream error (code %d): %s", op, e.Code, msg)
	}
	return fmt.Errorf("voice: vertex %s stream error: %s", op, msg)
}

func abnormalFinishError(op, reason, message string) error {
	reason = strings.TrimSpace(reason)
	switch reason {
	case "", "STOP", "FINISH_REASON_UNSPECIFIED":
		return nil
	}
	msg := strings.TrimSpace(message)
	if msg != "" {
		return fmt.Errorf("voice: vertex %s stopped abnormally (%s): %s", op, reason, msg)
	}
	return fmt.Errorf("voice: vertex %s stopped abnormally (%s)", op, reason)
}

type sseAudioResp struct {
	Error      *sseError `json:"error"`
	Candidates []struct {
		FinishReason  string `json:"finishReason"`
		FinishMessage string `json:"finishMessage"`
		Content       struct {
			Parts []struct {
				InlineData *struct {
					MIMEType string `json:"mimeType"`
					Data     string `json:"data"`
				} `json:"inlineData"`
			} `json:"parts"`
		} `json:"content"`
	} `json:"candidates"`
}

type briefRequestBody struct {
	SystemInstruction *briefContent  `json:"systemInstruction,omitempty"`
	Contents          []briefContent `json:"contents"`
	GenerationConfig  briefGenConfig `json:"generationConfig"`
}

type briefContent struct {
	Role  string      `json:"role,omitempty"`
	Parts []briefPart `json:"parts"`
}

type briefPart struct {
	Text string `json:"text"`
}

type briefGenConfig struct {
	Temperature     float64              `json:"temperature,omitempty"`
	MaxOutputTokens int                  `json:"maxOutputTokens,omitempty"`
	ThinkingConfig  *briefThinkingConfig `json:"thinkingConfig,omitempty"`
}

type briefThinkingConfig struct {
	ThinkingLevel string `json:"thinkingLevel,omitempty"`
}

type sseTextResp struct {
	Error      *sseError `json:"error"`
	Candidates []struct {
		FinishReason  string `json:"finishReason"`
		FinishMessage string `json:"finishMessage"`
		Content       struct {
			Parts []struct {
				Text    string `json:"text"`
				Thought bool   `json:"thought"`
			} `json:"parts"`
		} `json:"content"`
	} `json:"candidates"`
}

// SpeakStream synthesizes req.Text and streams raw 24 kHz 16-bit mono L16 PCM
// chunks to onPCM. Every byte slice delivered to onPCM has an even length so
// 16-bit samples are never split across writes.
func (c *Client) SpeakStream(ctx context.Context, req SpeakRequest, onPCM func([]byte) error) error {
	if !c.TTSEnabled() {
		return errors.New("voice: text-to-speech is not configured")
	}
	if len(req.Text) > MaxTTSTextBytes {
		return fmt.Errorf("voice: text exceeds %d-byte limit", MaxTTSTextBytes)
	}
	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	if mode == "" {
		mode = "direct"
	}
	if mode != "direct" && mode != "brief" {
		return fmt.Errorf("voice: invalid tts mode %q", req.Mode)
	}
	if mode == "brief" && !c.TTSBriefEnabled() {
		return errors.New("voice: spoken brief mode is not configured")
	}
	voiceName := strings.TrimSpace(req.Voice)
	if !ValidateVoiceName(voiceName) {
		return fmt.Errorf("voice: invalid voice name %q", req.Voice)
	}
	if voiceName == "" {
		voiceName = c.cfg.TTS.Voice
	}
	// Extended library voices (e.g. "zh-cn-concierge-1") and custom designed
	// voices ("voice_...") carry their own persona; omit extra style notes if
	// using a custom designed voice to avoid persona drift.
	style := c.cfg.TTS.Style
	if strings.HasPrefix(voiceName, "voice_") {
		style = ""
	}

	emittedAny := false
	speakChunk := func(chunk string) error {
		chunk = strings.TrimSpace(chunk)
		if chunk == "" {
			return nil
		}
		// Reset per-chunk odd-byte carry so an incomplete trailing byte from a
		// prior chunk can never misalign subsequent Int16 samples.
		var carry []byte
		emitEven := func(raw []byte) error {
			if len(raw) == 0 {
				return nil
			}
			buf := raw
			if len(carry) > 0 {
				buf = make([]byte, len(carry)+len(raw))
				copy(buf, carry)
				copy(buf[len(carry):], raw)
				carry = nil
			}
			if len(buf)%2 != 0 {
				carry = []byte{buf[len(buf)-1]}
				buf = buf[:len(buf)-1]
			}
			if len(buf) == 0 {
				return nil
			}
			if err := onPCM(buf); err != nil {
				return err
			}
			emittedAny = true
			return nil
		}

		needPause := emittedAny
		return c.synthesizeChunkWithRetry(ctx, chunk, voiceName, style, func(pcm []byte) error {
			if needPause {
				needPause = false
				if err := onPCM(paragraphSilence); err != nil {
					return err
				}
			}
			return emitEven(pcm)
		})
	}

	if mode == "brief" {
		if err := c.speakBriefPipelined(ctx, req.Text, speakChunk); err != nil {
			return err
		}
		if !emittedAny {
			return errors.New("voice: upstream TTS returned empty audio")
		}
		return nil
	}

	cleaned := CleanMarkdownForSpeech(req.Text)
	chunks := ChunkSpeechText(cleaned, DefaultSpeechChunkRunes)
	if len(chunks) == 0 {
		return errors.New("voice: nothing speakable in text")
	}
	for _, chunk := range chunks {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := speakChunk(chunk); err != nil {
			return err
		}
	}
	if !emittedAny {
		return errors.New("voice: upstream TTS returned empty audio")
	}
	return nil
}

// speakBriefPipelined streams a conversational rewrite from BriefModel and
// feeds each completed paragraph straight into TTS so audio begins ~1.5-2s
// after clicking Listen rather than waiting for the entire rewrite.
func (c *Client) speakBriefPipelined(ctx context.Context, rawMarkdown string, speakChunk func(string) error) error {
	rawMarkdown = strings.TrimSpace(rawMarkdown)
	if rawMarkdown == "" {
		return errors.New("voice: nothing speakable in text")
	}

	token, err := c.bearerToken(ctx)
	if err != nil {
		return err
	}

	body, err := json.Marshal(briefRequestBody{
		SystemInstruction: &briefContent{
			Parts: []briefPart{{Text: briefSystemPrompt}},
		},
		Contents: []briefContent{{
			Role:  "user",
			Parts: []briefPart{{Text: rawMarkdown}},
		}},
		GenerationConfig: briefGenConfig{
			Temperature:     0.4,
			MaxOutputTokens: briefMaxOutputTokens,
			ThinkingConfig:  &briefThinkingConfig{ThinkingLevel: "LOW"},
		},
	})
	if err != nil {
		return fmt.Errorf("voice: marshal brief request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.briefStreamURL(), bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("voice: build brief request: %w", err)
	}
	httpReq.Header.Set("Authorization", "Bearer "+token)
	httpReq.Header.Set("Content-Type", "application/json")
	c.applyRequestHeaders(httpReq.Header)

	resp, err := c.streamClient.Do(httpReq)
	if err != nil {
		return fmt.Errorf("voice: brief rewrite request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return &apiError{op: "brief", status: resp.StatusCode, body: extractVertexErrorMessage(errBody)}
	}

	var acc strings.Builder
	spokeAny := false
	flushReady := func(final bool) error {
		for {
			s := acc.String()
			if !final {
				// Find the earliest paragraph boundary whose prefix is long
				// enough to synthesize cleanly without choppy micro-chunks.
				cut := -1
				search := 0
				for {
					rel := strings.Index(s[search:], "\n\n")
					if rel < 0 {
						break
					}
					end := search + rel
					if utf8.RuneCountInString(strings.TrimSpace(s[:end])) >= 40 {
						cut = end
						break
					}
					search = end + 2
				}
				if cut < 0 {
					return nil
				}
				para := strings.TrimSpace(s[:cut])
				rest := s[cut+2:]
				acc.Reset()
				acc.WriteString(rest)
				for _, ch := range ChunkSpeechText(CleanMarkdownForSpeech(para), DefaultSpeechChunkRunes) {
					spokeAny = true
					if err := speakChunk(ch); err != nil {
						return err
					}
				}
				continue
			}
			rem := strings.TrimSpace(s)
			acc.Reset()
			if rem == "" {
				return nil
			}
			for _, ch := range ChunkSpeechText(CleanMarkdownForSpeech(rem), DefaultSpeechChunkRunes) {
				spokeAny = true
				if err := speakChunk(ch); err != nil {
					return err
				}
			}
			return nil
		}
	}

	err = readSSEData(resp.Body, func(data []byte) error {
		var parsed sseTextResp
		if err := json.Unmarshal(data, &parsed); err != nil {
			return nil // skip malformed heartbeat
		}
		if parsed.Error != nil {
			return sseStreamError("brief", parsed.Error)
		}
		for _, cand := range parsed.Candidates {
			if err := abnormalFinishError("brief", cand.FinishReason, cand.FinishMessage); err != nil {
				return err
			}
			for _, part := range cand.Content.Parts {
				if part.Thought || part.Text == "" {
					continue
				}
				acc.WriteString(part.Text)
			}
		}
		return flushReady(false)
	})
	if err != nil {
		return err
	}
	if err := flushReady(true); err != nil {
		return err
	}
	if !spokeAny {
		return errors.New("voice: spoken brief produced no text")
	}
	return nil
}

func (c *Client) synthesizeChunkWithRetry(ctx context.Context, text, voiceName, style string, onPCM func([]byte) error) error {
	var lastErr error
	for attempt := 0; attempt < ttsMaxAttempts; attempt++ {
		if attempt > 0 {
			delay := retryDelays[min(attempt-1, len(retryDelays)-1)]
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(delay):
			}
		}
		emitted := false
		err := c.synthesizeChunkOnce(ctx, text, voiceName, style, func(pcm []byte) error {
			emitted = true
			return onPCM(pcm)
		})
		if err == nil {
			return nil
		}
		lastErr = err
		// Never retry after audio bytes were already streamed to the caller.
		if emitted {
			return err
		}
		var ae *apiError
		if !errors.As(err, &ae) || !ae.transient() {
			return err
		}
	}
	return lastErr
}

func (c *Client) synthesizeChunkOnce(ctx context.Context, text, voiceName, style string, onPCM func([]byte) error) error {
	token, err := c.bearerToken(ctx)
	if err != nil {
		return err
	}
	part := ttsPart{Text: text}
	if style != "" {
		part.SpeechMetadata = &speechMetadata{Style: style}
	}
	payload := ttsRequestBody{
		Contents: []ttsContent{{
			Role:  "user",
			Parts: []ttsPart{part},
		}},
		GenerationConfig: ttsGenConfig{
			ResponseModalities: []string{"AUDIO"},
			SpeechConfig: speechConfig{
				VoiceConfig: voiceConfig{Voice: voiceName},
			},
		},
	}
	rawBody, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("voice: marshal tts request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.ttsStreamURL(), bytes.NewReader(rawBody))
	if err != nil {
		return fmt.Errorf("voice: build tts request: %w", err)
	}
	httpReq.Header.Set("Authorization", "Bearer "+token)
	httpReq.Header.Set("Content-Type", "application/json")
	c.applyRequestHeaders(httpReq.Header)

	resp, err := c.streamClient.Do(httpReq)
	if err != nil {
		return fmt.Errorf("voice: vertex tts request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return &apiError{op: "tts", status: resp.StatusCode, body: extractVertexErrorMessage(errBody)}
	}

	return readSSEData(resp.Body, func(data []byte) error {
		var parsed sseAudioResp
		if err := json.Unmarshal(data, &parsed); err != nil {
			return nil
		}
		if parsed.Error != nil {
			return sseStreamError("tts", parsed.Error)
		}
		for _, cand := range parsed.Candidates {
			if err := abnormalFinishError("tts", cand.FinishReason, cand.FinishMessage); err != nil {
				return err
			}
			for _, part := range cand.Content.Parts {
				if part.InlineData == nil || part.InlineData.Data == "" {
					continue
				}
				pcm, err := base64.StdEncoding.DecodeString(part.InlineData.Data)
				if err != nil {
					return fmt.Errorf("voice: decode tts audio chunk: %w", err)
				}
				if len(pcm) > 0 {
					if err := onPCM(pcm); err != nil {
						return err
					}
				}
			}
		}
		return nil
	})
}

// readSSEData reads arbitrarily large `data: ...` SSE lines safely (unlike
// bufio.Scanner's 64 KiB cap, base64 audio frames can exceed 64 KiB).
func readSSEData(r io.Reader, onData func([]byte) error) error {
	br := bufio.NewReaderSize(r, 256*1024)
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			trimmed := bytes.TrimSpace(line)
			if bytes.HasPrefix(trimmed, []byte("data:")) {
				payload := bytes.TrimSpace(trimmed[len("data:"):])
				if len(payload) > 0 && !bytes.Equal(payload, []byte("[DONE]")) {
					if cbErr := onData(payload); cbErr != nil {
						return cbErr
					}
				}
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}
