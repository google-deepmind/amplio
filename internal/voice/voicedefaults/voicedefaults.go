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

// Package voicedefaults holds the [voice] defaults that both internal/config
// and internal/voice apply. It is a leaf package so config can share them
// without importing voice and its Vertex AI and WebSocket dependencies.
package voicedefaults

// Defaults for Vertex AI speech-to-text and text-to-speech.
const (
	Location         = "us"
	Model            = "gemini-transcribe-1"
	LiveModel        = "gemini-transcribe-live-1"
	Mode             = "smart"
	TTSModel         = "gemini-3.8-flash-tts"
	TTSVoice         = "Sulafat"
	TTSStyle         = "warm, natural colleague explaining clearly"
	TTSBriefModel    = "gemini-3.8-flash"
	TTSBriefLocation = "global"
)
