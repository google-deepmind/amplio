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

import { describe, it } from "node:test";
import assert from "node:assert/strict";
import {
  TTSReplayCache,
  decodePCM16LEChunk,
  float32ToInt16,
  formatPlaybackClock,
  int16ToFloat32,
  slicePCMChunks,
  ttsCacheKey,
} from "./ttsPcm.ts";

describe("ttsPcm", () => {
  it("decodes Int16LE PCM across odd-byte network boundaries cleanly", () => {
    // Two samples: +16384 (0x00, 0x40) and -16384 (0x00, 0xC0), split 1 + 2 + 1 bytes.
    const r1 = decodePCM16LEChunk(new Uint8Array([0x00]), null);
    assert.equal(r1.samples.length, 0);
    assert.equal(r1.carry, 0x00);

    const r2 = decodePCM16LEChunk(new Uint8Array([0x40, 0x00]), r1.carry);
    assert.equal(r2.samples.length, 1);
    assert.ok(Math.abs(r2.samples[0] - 0.5) < 1e-6);
    assert.equal(r2.carry, 0x00);

    const r3 = decodePCM16LEChunk(new Uint8Array([0xc0]), r2.carry);
    assert.equal(r3.samples.length, 1);
    assert.ok(Math.abs(r3.samples[0] - -0.5) < 1e-6);
    assert.equal(r3.carry, null);
  });

  it("slices multi-chunk Float32 buffers from any mid-chunk sample offset", () => {
    const chunks = [
      new Float32Array([0.1, 0.2, 0.3]),
      new Float32Array([0.4, 0.5]),
      new Float32Array([0.6, 0.7, 0.8]),
    ];
    const sliced = slicePCMChunks(chunks, 4);
    assert.deepEqual(
      Array.from(sliced).map((x) => Math.round(x * 10)),
      [5, 6, 7, 8],
    );
    assert.equal(slicePCMChunks(chunks, 99).length, 0);
  });

  it("builds distinct cache keys by mode, voice, and content", () => {
    const k1 = ttsCacheKey("direct", "Sulafat", "hello world");
    const k2 = ttsCacheKey("brief", "Sulafat", "hello world");
    const k3 = ttsCacheKey("direct", "Achird", "hello world");
    const k4 = ttsCacheKey("direct", "Sulafat", "hello world!");
    assert.equal(new Set([k1, k2, k3, k4]).size, 4);
  });

  it("formats playback clock cleanly", () => {
    assert.equal(formatPlaybackClock(0), "0:00");
    assert.equal(formatPlaybackClock(65.9), "1:05");
    assert.equal(formatPlaybackClock(-3), "0:00");
  });

  it("round-trips decoded Int16 PCM through Int16 replay storage losslessly", () => {
    const raw = new Int16Array([-32768, -16384, -1, 0, 1, 16384, 32767]);
    const f32 = int16ToFloat32(raw);
    const back = float32ToInt16(f32);
    assert.deepEqual(back, raw);
  });

  it("bounds TTSReplayCache by both entry count and total samples with LRU eviction", () => {
    const cache = new TTSReplayCache(3, 100);
    cache.put("a", new Float32Array(40).fill(0.25));
    cache.put("b", new Float32Array(40).fill(0.5));
    assert.equal(cache.size, 2);
    assert.equal(cache.totalSamples, 80);

    // Touch "a" so "b" becomes LRU, then insert "c" (40 samples) -> evicts "b".
    const hitA = cache.get("a");
    assert.ok(hitA && hitA.length === 40 && Math.abs(hitA[0] - 0.25) < 1e-4);
    cache.put("c", new Float32Array(40).fill(-0.5));
    assert.equal(cache.size, 2);
    assert.equal(cache.totalSamples, 80);
    assert.equal(cache.get("b"), undefined);
    assert.ok(cache.get("a"));
    assert.ok(cache.get("c"));

    // Entry-count cap (3) evicts oldest even when sample cap allows more.
    cache.put("d", new Float32Array(10));
    cache.put("e", new Float32Array(10));
    assert.equal(cache.size, 3);
    assert.ok(cache.totalSamples <= 100);
    assert.equal(cache.get("a"), undefined);

    // Oversized entry (> maxSamples) is skipped without wiping smaller cached entries.
    const beforeSize = cache.size;
    const beforeSamples = cache.totalSamples;
    cache.put("huge", new Float32Array(101));
    assert.equal(cache.get("huge"), undefined);
    assert.equal(cache.size, beforeSize);
    assert.equal(cache.totalSamples, beforeSamples);
  });
});
