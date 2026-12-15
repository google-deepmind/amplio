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
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/auth"
	"cloud.google.com/go/auth/credentials"
	"github.com/gorilla/websocket"
)

const (
	// MaxAudioBytes bounds a single unary transcription upload (15 MiB raw,
	// ~20 MiB once base64-encoded inline for Vertex AI).
	MaxAudioBytes = 15 << 20

	// Defaults for Vertex AI STT and TTS (single source of truth shared by
	// internal/config and voice.NewClient).
	DefaultLocation      = "us"
	DefaultModel         = "gemini-transcribe-1"
	DefaultLiveModel     = "gemini-transcribe-live-1"
	DefaultMode          = "smart"
	MaxVocabulary        = 1000
	DefaultTTSModel      = "gemini-3.8-flash-tts"
	DefaultTTSVoice      = "Sulafat"
	DefaultTTSStyle      = "warm, natural colleague explaining clearly"
	DefaultTTSBriefModel = "gemini-3.8-flash"
	DefaultTTSBriefLoc   = "global"

	cloudPlatformScope = "https://www.googleapis.com/auth/cloud-platform"

	unaryMaxAttempts = 3
	wsWriteTimeout   = 10 * time.Second
	wsSetupTimeout   = 15 * time.Second
)

// retryDelays are short interactive backoffs for transient 429/5xx blips.
// A var so unit tests can zero them out.
var retryDelays = []time.Duration{300 * time.Millisecond, 900 * time.Millisecond}

// Config configures a Vertex AI Gemini Transcribe client.
type Config struct {
	Project    string
	Location   string // "global", "us", "eu", or a region like "us-central1" (default: DefaultLocation)
	Model      string // unary model (default: DefaultModel)
	LiveModel  string // live bidi model, e.g. DefaultLiveModel ("" = disabled)
	Mode       string // "smart" or "verbatim" (default: DefaultMode)
	Languages  []string
	Vocabulary []string
	TTS        TTSConfig
	extraConfig

	// Optional test overrides (production leaves these nil/empty).
	BaseURL     string             // e.g. "http://127.0.0.1:12345"
	WSBaseURL   string             // e.g. "ws://127.0.0.1:12345"
	HTTPClient  *http.Client       // defaults to &http.Client{Timeout: 45s}
	TokenSource auth.TokenProvider // defaults to ADC
}

// Client calls Vertex AI Gemini Transcribe (unary REST and live WebSocket) and
// Gemini TTS (SSE streaming audio synthesis).
type Client struct {
	cfg          Config
	httpClient   *http.Client
	streamClient *http.Client // no fixed total timeout; relies on ctx + ResponseHeaderTimeout
	tokens       auth.TokenProvider
	extraClient
}

// NewClient constructs a Vertex AI voice transcription client backed by ADC
// (or cfg.TokenSource in tests).
func NewClient(cfg Config) (*Client, error) {
	cfg.Project = strings.TrimSpace(cfg.Project)
	if cfg.Project == "" {
		return nil, fmt.Errorf("voice: project is required")
	}
	cfg.Location = strings.TrimSpace(cfg.Location)
	if cfg.Location == "" {
		cfg.Location = DefaultLocation
	}
	cfg.Model = strings.TrimSpace(cfg.Model)
	if cfg.Model == "" {
		cfg.Model = DefaultModel
	}
	cfg.LiveModel = strings.TrimSpace(cfg.LiveModel)
	cfg.Mode = normalizeMode(cfg.Mode)
	if cfg.Mode == "" {
		cfg.Mode = DefaultMode
	}
	if cfg.TTS.Enabled {
		cfg.TTS.Location = strings.TrimSpace(cfg.TTS.Location)
		if cfg.TTS.Location == "" {
			cfg.TTS.Location = cfg.Location
		}
		cfg.TTS.Model = strings.TrimSpace(cfg.TTS.Model)
		if cfg.TTS.Model == "" {
			cfg.TTS.Model = DefaultTTSModel
		}
		cfg.TTS.Voice = strings.TrimSpace(cfg.TTS.Voice)
		if cfg.TTS.Voice == "" {
			cfg.TTS.Voice = DefaultTTSVoice
		}
		cfg.TTS.Style = strings.TrimSpace(cfg.TTS.Style)
		cfg.TTS.BriefModel = strings.TrimSpace(cfg.TTS.BriefModel)
		cfg.TTS.BriefLocation = strings.TrimSpace(cfg.TTS.BriefLocation)
		if cfg.TTS.BriefLocation == "" {
			cfg.TTS.BriefLocation = DefaultTTSBriefLoc
		}
	}
	tokens := cfg.TokenSource
	if tokens == nil {
		creds, err := credentials.DetectDefault(&credentials.DetectOptions{
			Scopes: []string{cloudPlatformScope},
		})
		if err != nil {
			return nil, fmt.Errorf("voice: detect ADC credentials: %w", err)
		}
		tokens = creds
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 45 * time.Second}
	}
	streamTransport := hc.Transport
	if streamTransport == nil {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.ResponseHeaderTimeout = 25 * time.Second
		streamTransport = tr
	}
	sc := &http.Client{Transport: streamTransport}
	return &Client{
		cfg:          cfg,
		httpClient:   hc,
		streamClient: sc,
		tokens:       tokens,
		extraClient:  initExtraClient(cfg.extraConfig),
	}, nil
}

// LiveEnabled reports whether a live streaming model is configured.
func (c *Client) LiveEnabled() bool { return c.cfg.LiveModel != "" }

// Mode returns the configured default transcription mode ("smart" or "verbatim").
func (c *Client) Mode() string { return c.cfg.Mode }

// VertexHost returns the aiplatform endpoint host for a Vertex location,
// matching google.golang.org/genai's routing:
//   - "global" (or empty) → "aiplatform.googleapis.com"
//   - "us" / "eu" (multi-region REP) → "aiplatform.<loc>.rep.googleapis.com"
//   - regional (e.g. "us-central1") → "<loc>-aiplatform.googleapis.com"
func VertexHost(location string) string {
	loc := strings.ToLower(strings.TrimSpace(location))
	switch loc {
	case "", "global":
		return "aiplatform.googleapis.com"
	case "us", "eu":
		return "aiplatform." + loc + ".rep.googleapis.com"
	default:
		return loc + "-aiplatform.googleapis.com"
	}
}

func normalizeMode(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "smart":
		return "smart"
	case "verbatim":
		return "verbatim"
	default:
		return ""
	}
}

// NormalizeMIMEType strips codec parameters (e.g. "audio/webm;codecs=opus" →
// "audio/webm") and validates against audio MIME types accepted by Vertex AI.
func NormalizeMIMEType(raw string) (string, error) {
	base, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(raw)), ";")
	base = strings.TrimSpace(base)
	switch base {
	case "audio/webm", "audio/wav", "audio/ogg", "audio/mp4", "audio/mpeg", "audio/flac", "audio/aac":
		return base, nil
	case "audio/x-wav", "audio/wave":
		return "audio/wav", nil
	case "audio/mp3":
		return "audio/mpeg", nil
	default:
		return "", fmt.Errorf("unsupported audio content-type %q", raw)
	}
}

// TranscribeRequest holds one unary audio transcription request.
type TranscribeRequest struct {
	Audio     []byte
	MIMEType  string
	Mode      string   // optional override: "smart" or "verbatim"
	Languages []string // optional override
	NonSilent bool     // true when client detected speech (enables empty-result retry)
}

type apiError struct {
	op     string // optional operation label; defaults to "transcribe"
	status int
	body   string
}

func (e *apiError) Error() string {
	op := e.op
	if op == "" {
		op = "transcribe"
	}
	return fmt.Sprintf("vertex %s HTTP %d: %s", op, e.status, e.body)
}

func (e *apiError) transient() bool {
	return e.status == http.StatusTooManyRequests || (e.status >= 500 && e.status <= 599)
}

type audioTranscriptionConfig struct {
	LanguageCodes    []string `json:"languageCodes,omitempty"`
	CustomVocabulary []string `json:"customVocabulary,omitempty"`
	Mode             string   `json:"mode,omitempty"`
}

func (c *Client) buildATC(modeOverride string, langOverride []string, includeVocab bool) audioTranscriptionConfig {
	mode := c.cfg.Mode
	if m := normalizeMode(modeOverride); m != "" {
		mode = m
	}
	langs := c.cfg.Languages
	if len(langOverride) > 0 {
		langs = langOverride
	}
	atc := audioTranscriptionConfig{
		LanguageCodes: langs,
	}
	if mode == "smart" {
		atc.Mode = "SMART"
	}
	if includeVocab && len(c.cfg.Vocabulary) > 0 {
		atc.CustomVocabulary = c.cfg.Vocabulary
	}
	return atc
}

func (c *Client) unaryURL() string {
	base := c.cfg.BaseURL
	if base == "" {
		base = "https://" + VertexHost(c.cfg.Location)
	}
	base = strings.TrimRight(base, "/")
	return fmt.Sprintf("%s/v1beta1/projects/%s/locations/%s/publishers/google/models/%s:generateContent",
		base,
		url.PathEscape(c.cfg.Project),
		url.PathEscape(c.cfg.Location),
		url.PathEscape(c.cfg.Model),
	)
}

func (c *Client) liveWSURL() string {
	base := c.cfg.WSBaseURL
	if base == "" {
		base = "wss://" + VertexHost(c.cfg.Location)
	}
	base = strings.TrimRight(base, "/")
	return base + "/ws/google.cloud.aiplatform.v1beta1.LlmBidiService/BidiGenerateContent"
}

func (c *Client) bearerToken(ctx context.Context) (string, error) {
	tok, err := c.tokens.Token(ctx)
	if err != nil {
		return "", fmt.Errorf("voice: fetch auth token: %w", err)
	}
	if tok == nil || tok.Value == "" {
		return "", fmt.Errorf("voice: auth provider returned empty token")
	}
	return tok.Value, nil
}

// Transcribe sends a recorded audio clip to Vertex AI generateContent and
// returns the cleaned transcript text.
func (c *Client) Transcribe(ctx context.Context, req TranscribeRequest) (string, error) {
	if len(req.Audio) == 0 {
		return "", fmt.Errorf("voice: audio payload is empty")
	}
	if len(req.Audio) > MaxAudioBytes {
		return "", fmt.Errorf("voice: audio payload exceeds %d bytes", MaxAudioBytes)
	}
	mime, err := NormalizeMIMEType(req.MIMEType)
	if err != nil {
		return "", err
	}
	if req.Mode != "" && normalizeMode(req.Mode) == "" {
		return "", fmt.Errorf("voice: invalid mode %q", req.Mode)
	}

	b64 := base64.StdEncoding.EncodeToString(req.Audio)
	includeVocab := len(c.cfg.Vocabulary) > 0

	call := func(withVocab bool) (string, error) {
		return c.transcribeWithRetry(ctx, mime, b64, c.buildATC(req.Mode, req.Languages, withVocab))
	}

	text, err := call(includeVocab)
	if err != nil && includeVocab {
		var ae *apiError
		if errors.As(err, &ae) && ae.status == http.StatusBadRequest {
			// Fail open if a vocabulary term caused HTTP 400.
			slog.Warn("voice transcribe HTTP 400 with customVocabulary; retrying without vocabulary", "error", ae.body)
			includeVocab = false
			text, err = call(false)
		}
	}
	if err != nil {
		return "", err
	}

	// Non-silent audio occasionally yields an empty transcript on ASR models;
	// retry once silently when the caller confirmed speech energy was present.
	if text == "" && req.NonSilent {
		retryText, retryErr := call(includeVocab)
		if retryErr == nil && retryText != "" {
			text = retryText
		}
	}
	return CollapseCJKSpaces(strings.TrimSpace(text)), nil
}

func (c *Client) transcribeWithRetry(ctx context.Context, mime, b64 string, atc audioTranscriptionConfig) (string, error) {
	var lastErr error
	for attempt := 0; attempt < unaryMaxAttempts; attempt++ {
		text, err := c.transcribeOnce(ctx, mime, b64, atc)
		if err == nil {
			return text, nil
		}
		lastErr = err
		var ae *apiError
		if !errors.As(err, &ae) || !ae.transient() || attempt == unaryMaxAttempts-1 {
			return "", err
		}
		delay := retryDelays[min(attempt, len(retryDelays)-1)]
		if delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return "", ctx.Err()
			case <-timer.C:
			}
		}
	}
	return "", lastErr
}

func (c *Client) transcribeOnce(ctx context.Context, mime, b64 string, atc audioTranscriptionConfig) (string, error) {
	tok, err := c.bearerToken(ctx)
	if err != nil {
		return "", err
	}
	payload := map[string]any{
		"contents": []map[string]any{
			{
				"role": "user",
				"parts": []map[string]any{
					{
						"inlineData": map[string]string{
							"mimeType": mime,
							"data":     b64,
						},
					},
				},
			},
		},
		"generationConfig": map[string]any{
			"audioTranscriptionConfig": atc,
		},
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("voice: marshal request: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.unaryURL(), bytes.NewReader(bodyBytes))
	if err != nil {
		return "", fmt.Errorf("voice: build request: %w", err)
	}
	httpReq.Header.Set("Authorization", "Bearer "+tok)
	httpReq.Header.Set("Content-Type", "application/json")
	c.applyRequestHeaders(httpReq.Header)

	resp, err := c.httpClient.Do(httpReq) //nolint:gosec // G704: URL is constructed from server config (Vertex AI endpoint)
	if err != nil {
		return "", fmt.Errorf("voice: request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return "", fmt.Errorf("voice: read response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := extractVertexErrorMessage(respBody)
		return "", &apiError{status: resp.StatusCode, body: msg}
	}

	var parsed struct {
		Candidates []struct {
			Content struct {
				Parts []struct {
					Text               string `json:"text"`
					Thought            bool   `json:"thought"`
					AudioTranscription *struct {
						Text string `json:"text"`
					} `json:"audioTranscription"`
				} `json:"parts"`
			} `json:"content"`
		} `json:"candidates"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return "", fmt.Errorf("voice: decode response: %w", err)
	}
	var out strings.Builder
	for _, cand := range parsed.Candidates {
		for _, p := range cand.Content.Parts {
			if p.Thought {
				continue
			}
			if p.Text != "" {
				out.WriteString(p.Text)
			} else if p.AudioTranscription != nil && p.AudioTranscription.Text != "" {
				out.WriteString(p.AudioTranscription.Text)
			}
		}
	}
	return strings.TrimSpace(out.String()), nil
}

func extractVertexErrorMessage(body []byte) string {
	var e struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &e) == nil && strings.TrimSpace(e.Error.Message) != "" {
		return strings.TrimSpace(e.Error.Message)
	}
	s := strings.TrimSpace(string(body))
	if len(s) > 240 {
		return s[:240] + "…"
	}
	return s
}

// LiveOptions configures a single streaming dictation session.
type LiveOptions struct {
	Mode      string   // optional override: "smart" or "verbatim"
	Languages []string // optional override
}

// LiveUpdate is one event emitted by a LiveSession.
type LiveUpdate struct {
	Text  string
	Final bool
	Done  bool
	Err   error
}

// LiveSession wraps one Vertex AI BidiGenerateContent WebSocket dictation stream.
type LiveSession struct {
	conn      *websocket.Conn
	vocab     []string
	writeMu   sync.Mutex
	endOnce   sync.Once
	closeOnce sync.Once
	done      chan struct{}
	updates   chan LiveUpdate
}

// StartLive opens a Vertex AI BidiGenerateContent WebSocket session, completes
// the setup handshake (waiting for setupComplete before sending audio), and
// signals activityStart.
func (c *Client) StartLive(ctx context.Context, opts LiveOptions) (*LiveSession, error) {
	if c.cfg.LiveModel == "" {
		return nil, fmt.Errorf("voice: live streaming model is not configured")
	}
	if opts.Mode != "" && normalizeMode(opts.Mode) == "" {
		return nil, fmt.Errorf("voice: invalid mode %q", opts.Mode)
	}

	includeVocab := len(c.cfg.Vocabulary) > 0
	sess, err := c.startLiveOnce(ctx, opts, includeVocab)
	if err != nil && includeVocab && isVocabSetupError(err) {
		slog.Warn("voice live setup failed with customVocabulary; retrying without vocabulary", "error", err)
		return c.startLiveOnce(ctx, opts, false)
	}
	return sess, err
}

func isVocabSetupError(err error) bool {
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "vocabulary") || strings.Contains(s, "1007") || strings.Contains(s, "invalid argument")
}

func (c *Client) startLiveOnce(ctx context.Context, opts LiveOptions, includeVocab bool) (*LiveSession, error) {
	tok, err := c.bearerToken(ctx)
	if err != nil {
		return nil, err
	}
	headers := http.Header{
		"Authorization": []string{"Bearer " + tok},
	}
	c.applyRequestHeaders(headers)

	dialer := websocket.Dialer{
		Proxy:            http.ProxyFromEnvironment,
		HandshakeTimeout: wsSetupTimeout,
	}
	conn, resp, err := dialer.DialContext(ctx, c.liveWSURL(), headers)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		if resp != nil {
			return nil, fmt.Errorf("voice live dial HTTP %d: %w", resp.StatusCode, err)
		}
		return nil, fmt.Errorf("voice live dial: %w", err)
	}

	modelResource := fmt.Sprintf("projects/%s/locations/%s/publishers/google/models/%s",
		c.cfg.Project, c.cfg.Location, c.cfg.LiveModel)
	setupMsg := map[string]any{
		"setup": map[string]any{
			"model": modelResource,
			"generationConfig": map[string]any{
				"responseModalities": []string{"TEXT"},
			},
			"realtimeInputConfig": map[string]any{
				"automaticActivityDetection": map[string]any{
					"disabled": true,
				},
			},
			"inputAudioTranscription": c.buildATC(opts.Mode, opts.Languages, includeVocab),
		},
	}

	// Close the socket immediately if the caller cancels ctx during setup.
	stopCancelWatch := context.AfterFunc(ctx, func() { _ = conn.Close() })
	setupSucceeded := false
	defer func() {
		if !setupSucceeded {
			stopCancelWatch()
		}
	}()

	if err := conn.SetWriteDeadline(time.Now().Add(wsSetupTimeout)); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("voice live set write deadline: %w", err)
	}
	if err := conn.WriteJSON(setupMsg); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("voice live send setup: %w", err)
	}

	// Must wait for setupComplete before sending any audio frames; otherwise
	// Vertex AI can cancel short sessions with empty transcriptions.
	setupDeadline := time.Now().Add(wsSetupTimeout)
	if dl, ok := ctx.Deadline(); ok && dl.Before(setupDeadline) {
		setupDeadline = dl
	}
	if err := conn.SetReadDeadline(setupDeadline); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("voice live set read deadline: %w", err)
	}
	_, raw, err := conn.ReadMessage()
	if err != nil {
		_ = conn.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("voice live await setupComplete: %w", err)
	}
	var setupResp struct {
		SetupComplete json.RawMessage `json:"setupComplete"`
	}
	if err := json.Unmarshal(raw, &setupResp); err != nil || len(setupResp.SetupComplete) == 0 {
		_ = conn.Close()
		return nil, fmt.Errorf("voice live unexpected setup response: %s", extractVertexErrorMessage(raw))
	}
	if err := conn.SetReadDeadline(time.Time{}); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("voice live clear read deadline: %w", err)
	}

	// Start the manual speech turn immediately after setupComplete.
	if err := conn.SetWriteDeadline(time.Now().Add(wsWriteTimeout)); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("voice live set activityStart deadline: %w", err)
	}
	if err := conn.WriteJSON(map[string]any{
		"realtimeInput": map[string]any{"activityStart": map[string]any{}},
	}); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("voice live send activityStart: %w", err)
	}

	// Setup ctx may be shorter than the session lifetime; detach the watcher now.
	setupSucceeded = true
	if !stopCancelWatch() {
		// ctx cancelled right at the boundary; conn is closing.
		return nil, ctx.Err()
	}

	s := &LiveSession{
		conn:    conn,
		vocab:   c.cfg.Vocabulary,
		done:    make(chan struct{}),
		updates: make(chan LiveUpdate, 64),
	}
	go s.readLoop()
	return s, nil
}

// Updates returns the channel of streaming interim/final transcription events.
// Closed when the upstream WebSocket terminates or Close is called.
func (s *LiveSession) Updates() <-chan LiveUpdate { return s.updates }

// SendAudio streams one 16 kHz mono Int16LE PCM chunk to Vertex AI.
func (s *LiveSession) SendAudio(pcm16k []byte) error {
	if len(pcm16k) == 0 {
		return nil
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	select {
	case <-s.done:
		return errors.New("voice live session closed")
	default:
	}
	if err := s.conn.SetWriteDeadline(time.Now().Add(wsWriteTimeout)); err != nil {
		return err
	}
	return s.conn.WriteJSON(map[string]any{
		"realtimeInput": map[string]any{
			"audio": map[string]string{
				"mimeType": "audio/pcm;rate=16000",
				"data":     base64.StdEncoding.EncodeToString(pcm16k),
			},
		},
	})
}

// EndAudio signals the end of the spoken turn so Vertex AI finalizes the
// transcript (including SMART cleanup). Safe to call multiple times.
func (s *LiveSession) EndAudio() error {
	var sendErr error
	s.endOnce.Do(func() {
		s.writeMu.Lock()
		defer s.writeMu.Unlock()
		select {
		case <-s.done:
			return
		default:
		}
		if err := s.conn.SetWriteDeadline(time.Now().Add(wsWriteTimeout)); err != nil {
			sendErr = err
			return
		}
		sendErr = s.conn.WriteJSON(map[string]any{
			"realtimeInput": map[string]any{"activityEnd": map[string]any{}},
		})
	})
	return sendErr
}

// Close terminates the upstream WebSocket and stops the reader goroutine.
func (s *LiveSession) Close() error {
	var closeErr error
	s.closeOnce.Do(func() {
		close(s.done)
		s.writeMu.Lock()
		_ = s.conn.WriteControl(
			websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""),
			time.Now().Add(time.Second),
		)
		closeErr = s.conn.Close()
		s.writeMu.Unlock()
	})
	return closeErr
}

func (s *LiveSession) emit(u LiveUpdate) bool {
	select {
	case s.updates <- u:
		return true
	case <-s.done:
		return false
	}
}

func (s *LiveSession) readLoop() {
	defer close(s.updates)
	for {
		_, raw, err := s.conn.ReadMessage()
		if err != nil {
			select {
			case <-s.done:
				return
			default:
			}
			// Only CloseNormalClosure (1000) is clean; CloseGoingAway (1001) or
			// abrupt disconnects must surface as an error so callers fall back
			// instead of assuming finalization succeeded.
			if websocket.IsCloseError(err, websocket.CloseNormalClosure) {
				return
			}
			s.emit(LiveUpdate{Err: err})
			return
		}

		var msg struct {
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
			GoAway        json.RawMessage `json:"goAway"`
			ServerContent *struct {
				InterimInputTranscription *struct {
					Text string `json:"text"`
				} `json:"interimInputTranscription"`
				InputTranscription *struct {
					Text string `json:"text"`
				} `json:"inputTranscription"`
				TurnComplete       bool `json:"turnComplete"`
				GenerationComplete bool `json:"generationComplete"`
			} `json:"serverContent"`
		}
		if err := json.Unmarshal(raw, &msg); err != nil {
			continue
		}
		if msg.Error != nil && strings.TrimSpace(msg.Error.Message) != "" {
			s.emit(LiveUpdate{Err: errors.New(strings.TrimSpace(msg.Error.Message))})
			return
		}
		if len(msg.GoAway) > 0 {
			s.emit(LiveUpdate{Err: errors.New("vertex live session going away")})
			return
		}
		if msg.ServerContent == nil {
			continue
		}
		sc := msg.ServerContent
		// Emit finalized text before any residual interim if both appear in one frame.
		if sc.InputTranscription != nil && sc.InputTranscription.Text != "" {
			if !s.emit(LiveUpdate{
				Text:  CollapseCJKSpaces(strings.TrimSpace(sc.InputTranscription.Text)),
				Final: true,
			}) {
				return
			}
		}
		if sc.InterimInputTranscription != nil && sc.InterimInputTranscription.Text != "" {
			interim := CollapseCJKSpaces(strings.TrimSpace(sc.InterimInputTranscription.Text))
			if interim != "" && !isVocabEcho(interim, s.vocab) {
				if !s.emit(LiveUpdate{
					Text:  interim,
					Final: false,
				}) {
					return
				}
			}
		}
		if sc.TurnComplete || sc.GenerationComplete {
			if !s.emit(LiveUpdate{Done: true}) {
				return
			}
		}
	}
}
