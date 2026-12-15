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

package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"amplio/internal/voice"

	"github.com/gorilla/websocket"
)

const (
	maxConcurrentVoice   = 4
	maxConcurrentTTS     = 3
	voiceUnaryTimeout    = 45 * time.Second
	voiceTTSTimeout      = 5 * time.Minute
	voiceLiveSetupTime   = 15 * time.Second
	voiceLiveMaxDuration = 5 * time.Minute
	voiceLiveFinalizeMax = 12 * time.Second
	voiceLiveFrameLimit  = 64 << 10
	// 5 minutes of 16 kHz mono 16-bit PCM = 300s * 32000 B/s.
	voiceLiveMaxPCMBytes = 5 * 60 * 32000
	voiceClientWriteWait = 5 * time.Second
)

// voiceLiveLimits allows unit tests to tighten per-session caps without
// mutating package globals (keeping tests parallel and -race clean).
type voiceLiveLimits struct {
	maxDuration time.Duration
	finalizeMax time.Duration
	maxPCMBytes int
}

func (s *Server) liveMaxDuration() time.Duration {
	if s.voiceLimit.maxDuration > 0 {
		return s.voiceLimit.maxDuration
	}
	return voiceLiveMaxDuration
}

func (s *Server) liveFinalizeMax() time.Duration {
	if s.voiceLimit.finalizeMax > 0 {
		return s.voiceLimit.finalizeMax
	}
	return voiceLiveFinalizeMax
}

func (s *Server) liveMaxPCMBytes() int {
	if s.voiceLimit.maxPCMBytes > 0 {
		return s.voiceLimit.maxPCMBytes
	}
	return voiceLiveMaxPCMBytes
}

func acquireSlot(sem chan struct{}) (release func(), ok bool) {
	if sem == nil {
		return func() {}, true
	}
	select {
	case sem <- struct{}{}:
		var once sync.Once
		return func() { once.Do(func() { <-sem }) }, true
	default:
		return nil, false
	}
}

func validateVoiceModeQuery(raw string) (string, bool) {
	raw = strings.ToLower(strings.TrimSpace(raw))
	if raw == "" || raw == "smart" || raw == "verbatim" {
		return raw, true
	}
	return "", false
}

// handleVoiceTranscribe handles POST /api/voice/transcribe: accepts raw audio
// bytes (audio/webm, audio/wav, audio/ogg, …) and returns {"text": "..."}.
func (s *Server) handleVoiceTranscribe(w http.ResponseWriter, r *http.Request) {
	if s.voice == nil {
		writeErr(w, http.StatusNotImplemented, "voice transcription is not configured")
		return
	}
	mode, ok := validateVoiceModeQuery(r.URL.Query().Get("mode"))
	if !ok {
		writeErr(w, http.StatusBadRequest, "invalid mode: want \"smart\" or \"verbatim\"")
		return
	}
	mime, err := voice.NormalizeMIMEType(r.Header.Get("Content-Type"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	release, acquired := acquireSlot(s.voiceSem)
	if !acquired {
		writeErr(w, http.StatusTooManyRequests, "too many concurrent voice sessions")
		return
	}
	defer release()

	r.Body = http.MaxBytesReader(w, r.Body, voice.MaxAudioBytes)
	audio, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeErr(w, http.StatusRequestEntityTooLarge, "audio recording exceeds 15 MiB limit")
			return
		}
		writeErr(w, http.StatusBadRequest, "failed to read audio body")
		return
	}
	if len(audio) == 0 {
		writeErr(w, http.StatusBadRequest, "audio body is empty")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), voiceUnaryTimeout)
	defer cancel()
	text, err := s.voice.Transcribe(ctx, voice.TranscribeRequest{
		Audio:     audio,
		MIMEType:  mime,
		Mode:      mode,
		NonSilent: r.URL.Query().Get("non_silent") == "1",
	})
	if err != nil {
		if errors.Is(err, context.Canceled) {
			writeErr(w, http.StatusRequestTimeout, "voice transcription cancelled")
			return
		}
		if errors.Is(err, context.DeadlineExceeded) {
			writeErr(w, http.StatusGatewayTimeout, "voice transcription timed out")
			return
		}
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"text": text})
}

// sameOriginWS enforces strict same-origin checks on browser WebSocket upgrades
// so cookie-authenticated sessions cannot be hijacked from another origin.
func sameOriginWS(r *http.Request) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	if r.TLS != nil && u.Scheme != "https" {
		return false
	}
	return strings.EqualFold(u.Host, r.Host)
}

type voiceLiveOut struct {
	Type  string `json:"type"` // ready | interim | final | done | error
	Text  string `json:"text,omitempty"`
	Error string `json:"error,omitempty"`
}

type voiceLiveIn struct {
	Type string `json:"type"` // stop | cancel
}

// handleVoiceLive handles GET /api/voice/live: upgrades to a same-origin
// WebSocket and bridges 16 kHz mono Int16LE PCM binary frames to Vertex AI's
// streaming BidiGenerateContent API.
func (s *Server) handleVoiceLive(w http.ResponseWriter, r *http.Request) {
	if s.voice == nil || !s.voice.LiveEnabled() {
		writeErr(w, http.StatusNotImplemented, "live voice streaming is not configured")
		return
	}
	mode, ok := validateVoiceModeQuery(r.URL.Query().Get("mode"))
	if !ok {
		writeErr(w, http.StatusBadRequest, "invalid mode: want \"smart\" or \"verbatim\"")
		return
	}
	release, acquired := acquireSlot(s.voiceSem)
	if !acquired {
		writeErr(w, http.StatusTooManyRequests, "too many concurrent voice sessions")
		return
	}
	defer release()

	upgrader := websocket.Upgrader{
		ReadBufferSize:  16384,
		WriteBufferSize: 4096,
		CheckOrigin:     sameOriginWS,
	}
	clientWS, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer func() { _ = clientWS.Close() }()
	clientWS.SetReadLimit(voiceLiveFrameLimit)

	var writeMu sync.Mutex
	sendClient := func(msg voiceLiveOut) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		if err := clientWS.SetWriteDeadline(time.Now().Add(voiceClientWriteWait)); err != nil {
			return err
		}
		return clientWS.WriteJSON(msg)
	}

	setupCtx, setupCancel := context.WithTimeout(r.Context(), voiceLiveSetupTime)
	liveSess, err := s.voice.StartLive(setupCtx, voice.LiveOptions{Mode: mode})
	setupCancel()
	if err != nil {
		_ = sendClient(voiceLiveOut{Type: "error", Error: err.Error()})
		return
	}
	defer func() { _ = liveSess.Close() }()

	if err := sendClient(voiceLiveOut{Type: "ready"}); err != nil {
		return
	}

	var stopped atomic.Bool
	unblockClient := func(closeCode int) {
		writeMu.Lock()
		_ = clientWS.WriteControl(
			websocket.CloseMessage,
			websocket.FormatCloseMessage(closeCode, ""),
			time.Now().Add(time.Second),
		)
		writeMu.Unlock()
		_ = clientWS.SetReadDeadline(time.Now())
	}

	forwardDone := make(chan struct{})
	go func() {
		defer close(forwardDone)
		for u := range liveSess.Updates() {
			if u.Err != nil {
				_ = sendClient(voiceLiveOut{Type: "error", Error: u.Err.Error()})
				_ = liveSess.Close()
				unblockClient(websocket.CloseInternalServerErr)
				return
			}
			if u.Text != "" {
				kind := "interim"
				if u.Final {
					kind = "final"
				}
				if err := sendClient(voiceLiveOut{Type: kind, Text: u.Text}); err != nil {
					_ = liveSess.Close()
					unblockClient(websocket.CloseGoingAway)
					return
				}
			}
			if u.Done {
				_ = sendClient(voiceLiveOut{Type: "done"})
				unblockClient(websocket.CloseNormalClosure)
				return
			}
		}
		// Upstream closed without sending TurnComplete/GenerationComplete:
		// never synthesize a bogus "done" (which would mask truncation).
		if stopped.Load() {
			_ = sendClient(voiceLiveOut{Type: "error", Error: "upstream closed before finalizing transcript"})
		} else {
			_ = sendClient(voiceLiveOut{Type: "error", Error: "upstream live stream closed"})
		}
		_ = liveSess.Close()
		unblockClient(websocket.CloseInternalServerErr)
	}()

	// Enforce a hard maximum duration so an idle tab never pins a Vertex stream.
	maxTimer := time.AfterFunc(s.liveMaxDuration(), func() {
		if stopped.CompareAndSwap(false, true) {
			_ = liveSess.EndAudio()
		}
		_ = clientWS.SetReadDeadline(time.Now())
	})
	defer maxTimer.Stop()

	maxPCM := s.liveMaxPCMBytes()
	totalPCM := 0
	for {
		msgType, data, err := clientWS.ReadMessage()
		if err != nil {
			// If maxTimer triggered stop, wait briefly for finalization;
			// otherwise the client disconnected, so close upstream immediately.
			if !stopped.Load() {
				_ = liveSess.Close()
			}
			break
		}
		switch msgType {
		case websocket.BinaryMessage:
			if stopped.Load() || len(data) == 0 {
				continue
			}
			if totalPCM+len(data) > maxPCM {
				if stopped.CompareAndSwap(false, true) {
					_ = liveSess.EndAudio()
				}
				goto waitFinalize
			}
			totalPCM += len(data)
			if err := liveSess.SendAudio(data); err != nil {
				_ = sendClient(voiceLiveOut{Type: "error", Error: err.Error()})
				_ = liveSess.Close()
				<-forwardDone
				return
			}
		case websocket.TextMessage:
			var ctrl voiceLiveIn
			if err := json.Unmarshal(data, &ctrl); err != nil {
				continue
			}
			switch ctrl.Type {
			case "stop":
				if stopped.CompareAndSwap(false, true) {
					if err := liveSess.EndAudio(); err != nil {
						_ = sendClient(voiceLiveOut{Type: "error", Error: err.Error()})
						_ = liveSess.Close()
						<-forwardDone
						return
					}
				}
				goto waitFinalize
			case "cancel":
				_ = liveSess.Close()
				<-forwardDone
				return
			}
		}
	}

waitFinalize:
	if stopped.Load() {
		timer := time.NewTimer(s.liveFinalizeMax())
		defer timer.Stop()
		select {
		case <-forwardDone:
		case <-timer.C:
			_ = sendClient(voiceLiveOut{Type: "error", Error: "timed out waiting for final transcript"})
			_ = liveSess.Close()
			<-forwardDone
		}
	} else {
		<-forwardDone
	}
}

type voiceSpeakBody struct {
	Text  string `json:"text"`
	Mode  string `json:"mode,omitempty"`  // "direct" (default) or "brief"
	Voice string `json:"voice,omitempty"` // optional voice override
}

// handleVoiceSpeak handles POST /api/voice/speak: synthesizes Markdown/text
// via Vertex AI Gemini TTS and streams raw 24 kHz mono 16-bit signed LE PCM
// chunks as they arrive. Headers are deferred until the first audio bytes
// arrive so upstream errors return clean JSON HTTP error codes.
func (s *Server) handleVoiceSpeak(w http.ResponseWriter, r *http.Request) {
	if s.voice == nil || !s.voice.TTSEnabled() {
		writeErr(w, http.StatusNotImplemented, "voice playback is not configured")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, voice.MaxTTSTextBytes+4096)
	var body voiceSpeakBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeErr(w, http.StatusRequestEntityTooLarge, "text exceeds 128 KiB limit")
			return
		}
		writeErr(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if len(body.Text) > voice.MaxTTSTextBytes {
		writeErr(w, http.StatusRequestEntityTooLarge, "text exceeds 128 KiB limit")
		return
	}
	if strings.TrimSpace(body.Text) == "" {
		writeErr(w, http.StatusBadRequest, "text is empty")
		return
	}
	mode := strings.ToLower(strings.TrimSpace(body.Mode))
	if mode == "" {
		mode = "direct"
	}
	if mode != "direct" && mode != "brief" {
		writeErr(w, http.StatusBadRequest, "invalid mode: want \"direct\" or \"brief\"")
		return
	}
	if mode == "brief" && !s.voice.TTSBriefEnabled() {
		writeErr(w, http.StatusBadRequest, "spoken brief mode is not configured")
		return
	}
	if !voice.ValidateVoiceName(strings.TrimSpace(body.Voice)) {
		writeErr(w, http.StatusBadRequest, "invalid voice name")
		return
	}
	if mode == "direct" && voice.CleanMarkdownForSpeech(body.Text) == "" {
		writeErr(w, http.StatusBadRequest, "nothing speakable in text")
		return
	}

	release, acquired := acquireSlot(s.ttsSem)
	if !acquired {
		writeErr(w, http.StatusTooManyRequests, "too many concurrent voice playback streams")
		return
	}
	defer release()

	ctx, cancel := context.WithTimeout(r.Context(), voiceTTSTimeout)
	defer cancel()

	rc := http.NewResponseController(w)
	wroteHeader := false
	err := s.voice.SpeakStream(ctx, voice.SpeakRequest{
		Text:  body.Text,
		Mode:  mode,
		Voice: strings.TrimSpace(body.Voice),
	}, func(pcm []byte) error {
		if !wroteHeader {
			wroteHeader = true
			w.Header().Set("Content-Type", "audio/l16; rate="+strconv.Itoa(voice.TTSSampleRate)+"; channels=1")
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.Header().Set("X-Accel-Buffering", "no")
			w.Header().Set("X-Amplio-Audio-Rate", strconv.Itoa(voice.TTSSampleRate))
			w.WriteHeader(http.StatusOK)
		}
		// Bound each write so a TCP-stalled client cannot hold a TTS slot indefinitely.
		_ = rc.SetWriteDeadline(time.Now().Add(15 * time.Second))
		if _, werr := w.Write(pcm); werr != nil {
			return werr
		}
		_ = rc.Flush()
		return nil
	})
	if err != nil {
		if !wroteHeader {
			if errors.Is(err, context.Canceled) {
				writeErr(w, http.StatusRequestTimeout, "voice playback cancelled")
				return
			}
			if errors.Is(err, context.DeadlineExceeded) {
				writeErr(w, http.StatusGatewayTimeout, "voice playback timed out")
				return
			}
			writeErr(w, http.StatusBadGateway, err.Error())
			return
		}
		// Headers were already flushed: if the client didn't disconnect, abort
		// the chunked stream cleanly so the browser surfaces an error rather
		// than treating truncated audio as a clean EOF and caching it.
		if r.Context().Err() == nil {
			slog.Warn("voice speak stream failed mid-response", "error", err)
			panic(http.ErrAbortHandler)
		}
	}
}
