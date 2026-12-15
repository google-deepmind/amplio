/**
 * Copyright 2026 Google LLC
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

// Web Audio pieces shared by the eager TTS controller (ttsState) and the
// lazy-loaded recorder and player; kept tiny so importing it pulls in neither.

interface WebkitAudioWindow extends Window {
  webkitAudioContext?: typeof AudioContext;
}

// The server streams TTS as raw 24 kHz mono L16 PCM (POST /api/voice/speak).
export const TTS_SAMPLE_RATE = 24000;

/** The browser's AudioContext constructor (webkit-prefixed on older Safari), if any. */
export function audioContextClass(): typeof AudioContext | undefined {
  if (typeof window === "undefined") return undefined;
  return window.AudioContext ?? (window as WebkitAudioWindow).webkitAudioContext;
}

/** A context at the TTS stream's rate (else the device's), or null without Web Audio. */
export function newTTSAudioContext(): AudioContext | null {
  const AC = audioContextClass();
  if (!AC) return null;
  try {
    return new AC({ sampleRate: TTS_SAMPLE_RATE });
  } catch {
    return new AC();
  }
}
