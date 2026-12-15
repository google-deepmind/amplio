/*
 Copyright 2026 Google LLC

 Licensed under the Apache License, Version 2.0 (the "License");
 you may not use this file except in compliance with the License.
 You may obtain a copy of the License at

     http://www.apache.org/licenses/LICENSE-2.0

 Unless required by applicable law or agreed to in writing, software
 distributed under the License is distributed on an "AS IS" BASIS,
 WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 See the License for the specific language governing permissions and
 limitations under the License.
*/

// Pure PCM decoding, chunk slicing, and cache-key utilities for streaming TTS
// playback (Node-testable without Web Audio globals).

import { TTS_SAMPLE_RATE } from "#lib/webAudio.ts";

export const TTS_RATES = [1, 1.25, 1.5, 1.75] as const;
export const MAX_TTS_CACHE_ENTRIES = 5;
// Cap total cached replay audio at 5 minutes of 24 kHz mono Int16 (~14.4 MB).
export const MAX_TTS_CACHE_SAMPLES = TTS_SAMPLE_RATE * 60 * 5;

export interface VoiceOption {
  id: string;
  label: string;
}

export const CURATED_TTS_VOICES: readonly VoiceOption[] = [
  { id: "Sulafat", label: "Sulafat · Warm" },
  { id: "zh-cn-concierge-1", label: "Mandarin · Male" },
  { id: "zh-cn-techagent-1", label: "Mandarin · Female" },
  { id: "Achird", label: "Achird · Friendly" },
  { id: "Despina", label: "Despina · Smooth" },
  { id: "Vindemiatrix", label: "Vindemiatrix · Gentle" },
  { id: "Charon", label: "Charon · Clear" },
];

// Decode streaming signed 16-bit little-endian PCM bytes into normalized [-1, 1]
// Float32 samples, carrying any trailing odd byte to the next network chunk.
export function decodePCM16LEChunk(
  chunk: Uint8Array,
  carry: number | null,
): { samples: Float32Array; carry: number | null } {
  if (chunk.length === 0) {
    return { samples: new Float32Array(0), carry };
  }
  let buf = chunk;
  if (carry !== null) {
    buf = new Uint8Array(chunk.length + 1);
    buf[0] = carry;
    buf.set(chunk, 1);
  }
  const usable = buf.length & ~1;
  const nextCarry = buf.length % 2 === 1 ? buf[buf.length - 1] : null;
  const count = usable >> 1;
  const samples = new Float32Array(count);
  const dv = new DataView(buf.buffer, buf.byteOffset, usable);
  for (let i = 0; i < count; i++) {
    samples[i] = dv.getInt16(i * 2, true) / 32768;
  }
  return { samples, carry: nextCarry };
}

// Concatenate an array of Float32Array PCM chunks into one contiguous buffer
// starting at sample offset `fromSample`.
export function slicePCMChunks(
  chunks: readonly Float32Array[],
  fromSample: number,
): Float32Array {
  let total = 0;
  for (const c of chunks) total += c.length;
  const start = Math.max(0, Math.min(Math.floor(fromSample), total));
  const out = new Float32Array(total - start);
  let skipped = 0;
  let dst = 0;
  for (const c of chunks) {
    if (skipped + c.length <= start) {
      skipped += c.length;
      continue;
    }
    const localStart = Math.max(0, start - skipped);
    const sub = localStart > 0 ? c.subarray(localStart) : c;
    out.set(sub, dst);
    dst += sub.length;
    skipped += c.length;
  }
  return out;
}

// Fast non-cryptographic FNV-1a hash for client-side replay LRU keys.
export function ttsCacheKey(mode: string, voice: string, text: string): string {
  let h1 = 0x811c9dc5;
  let h2 = 0x01000193;
  for (let i = 0; i < text.length; i++) {
    const ch = text.charCodeAt(i);
    h1 ^= ch;
    h1 = Math.imul(h1, 0x01000193);
    h2 ^= ch ^ (i & 0xff);
    h2 = Math.imul(h2, 0x85ebca6b);
  }
  return `${mode}|${voice}|${text.length}|${(h1 >>> 0).toString(36)}_${(h2 >>> 0).toString(36)}`;
}

export function float32ToInt16(samples: Float32Array): Int16Array {
  const out = new Int16Array(samples.length);
  for (let i = 0; i < samples.length; i++) {
    const v = Math.round(samples[i] * 32768);
    out[i] = v < -32768 ? -32768 : v > 32767 ? 32767 : v;
  }
  return out;
}

export function int16ToFloat32(samples: Int16Array): Float32Array {
  const out = new Float32Array(samples.length);
  for (let i = 0; i < samples.length; i++) {
    out[i] = samples[i] / 32768;
  }
  return out;
}

// LRU replay cache storing compact Int16 PCM bounded by both entry count and
// total sample count so long replies cannot grow browser memory unboundedly.
export class TTSReplayCache {
  #entries = new Map<string, Int16Array>();
  #totalSamples = 0;
  #maxEntries: number;
  #maxSamples: number;

  constructor(
    maxEntries = MAX_TTS_CACHE_ENTRIES,
    maxSamples = MAX_TTS_CACHE_SAMPLES,
  ) {
    this.#maxEntries = maxEntries;
    this.#maxSamples = maxSamples;
  }

  get size(): number {
    return this.#entries.size;
  }

  get totalSamples(): number {
    return this.#totalSamples;
  }

  get(key: string): Float32Array | undefined {
    const hit = this.#entries.get(key);
    if (!hit) return undefined;
    // Refresh LRU order.
    this.#entries.delete(key);
    this.#entries.set(key, hit);
    return int16ToFloat32(hit);
  }

  put(key: string, pcm: Float32Array): void {
    const prev = this.#entries.get(key);
    if (prev) {
      this.#entries.delete(key);
      this.#totalSamples -= prev.length;
    }
    if (pcm.length === 0 || pcm.length > this.#maxSamples) {
      return;
    }
    const compact = float32ToInt16(pcm);
    this.#entries.set(key, compact);
    this.#totalSamples += compact.length;
    while (
      this.#entries.size > this.#maxEntries ||
      this.#totalSamples > this.#maxSamples
    ) {
      const oldest = this.#entries.keys().next().value;
      if (oldest === undefined) break;
      const evicted = this.#entries.get(oldest)!;
      this.#entries.delete(oldest);
      this.#totalSamples -= evicted.length;
    }
  }
}

export function formatPlaybackClock(seconds: number): string {
  const s = Math.max(0, Math.floor(seconds));
  return `${Math.floor(s / 60)}:${String(s % 60).padStart(2, "0")}`;
}
