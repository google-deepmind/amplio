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

import { describe, it } from "node:test";
import assert from "node:assert/strict";
import {
  collapseCJKSpaces,
  escapeCancelsRecording,
  insertTranscript,
  sanitizeTranscript,
  transcriptSeparator,
} from "./voiceText.ts";
import {
  WORKLET_FRAME_SAMPLES,
  WORKLET_PROCESSOR_NAME,
  WORKLET_PROCESSOR_SRC,
  downsampleTo16kPCM,
  encodeWav16k,
  pcmRms,
} from "./voiceAudio.ts";

describe("voiceText", () => {
  it("collapses CJK-only spaces while keeping CJK-Latin boundaries", () => {
    assert.equal(
      collapseCJKSpaces("请 帮我 检查 一下 这个 git diff ， 然后 跑一遍 test 。"),
      "请帮我检查一下这个 git diff，然后跑一遍 test。",
    );
    assert.equal(collapseCJKSpaces("git diff ， git status"), "git diff，git status");
    assert.equal(
      collapseCJKSpaces("把 Vertex AI 的 WebSocket 连接 改成 60 秒"),
      "把 Vertex AI 的 WebSocket 连接改成 60 秒",
    );
    assert.equal(collapseCJKSpaces("（ git diff ）"), "（git diff）");
    assert.equal(collapseCJKSpaces("hello world"), "hello world");
  });

  it("computes CJK-aware transcript separators", () => {
    assert.equal(transcriptSeparator("", "你好"), "");
    assert.equal(transcriptSeparator("请帮我", "看看"), "");
    assert.equal(transcriptSeparator("请帮我", "git diff"), " ");
    assert.equal(transcriptSeparator("git diff", "看看"), " ");
    assert.equal(transcriptSeparator("git diff", "，然后"), "");
    assert.equal(transcriptSeparator("hello", "world"), " ");
    assert.equal(transcriptSeparator("hello ", "world"), "");
    assert.equal(transcriptSeparator("hello", "."), "");
  });

  it("inserts transcripts at cursor with clean spacing", () => {
    assert.deepEqual(insertTranscript("", 0, 0, "检查 git diff"), {
      text: "检查 git diff",
      caret: 11,
    });
    // Mid-sentence insertion between Chinese and English.
    assert.deepEqual(insertTranscript("请帮我看看", 3, 3, "Vertex AI"), {
      text: "请帮我 Vertex AI 看看",
      caret: 13,
    });
    // Replacing selected text.
    assert.deepEqual(insertTranscript("fix old bug", 4, 7, "timeout"), {
      text: "fix timeout bug",
      caret: 11,
    });
    // Chinese-to-Chinese insertion without extra space.
    assert.deepEqual(insertTranscript("请帮我", 3, 3, "检查一下"), {
      text: "请帮我检查一下",
      caret: 7,
    });
  });

  it("cancels a recording on Escape only when no picker, form or dialog should take it", () => {
    // A stand-in for a document or form: matches exactly the selectors given.
    const dom = (...present: string[]) => ({ querySelector: (sel: string) => (present.includes(sel) ? {} : null) });
    const esc = { key: "Escape", isComposing: false, defaultPrevented: false };
    const open = '[aria-expanded="true"]';

    assert.equal(escapeCancelsRecording(esc, dom(), dom()), true);
    assert.equal(escapeCancelsRecording(esc, dom(), null), true);
    // A composer picker left open without the focus (Safari doesn't focus a
    // clicked button) never saw the key: keep recording.
    assert.equal(escapeCancelsRecording(esc, dom(), dom(open)), false);
    assert.equal(escapeCancelsRecording(esc, dom("dialog[open]"), dom()), false);
    assert.equal(escapeCancelsRecording({ ...esc, defaultPrevented: true }, dom(), dom()), false);
    assert.equal(escapeCancelsRecording({ ...esc, isComposing: true }, dom(), dom()), false);
    assert.equal(escapeCancelsRecording({ ...esc, key: "Enter" }, dom(), dom()), false);
  });

  it("normalizes transcript whitespace without dropping words", () => {
    assert.equal(sanitizeTranscript("  请 帮我 看一下 git diff  "), "请帮我看一下 git diff");
    assert.equal(sanitizeTranscript("check snippet"), "check snippet");
  });

  it("downmixes and resamples 128-sample streaming quanta at 48 kHz and 44.1 kHz with zero dropped samples", () => {
    for (const rate of [48000, 44100]) {
      const state: { pos: number; tail?: Float32Array } = { pos: 0 };
      const full = new Float32Array(rate);
      for (let i = 0; i < rate; i++) {
        full[i] = Math.sin((2 * Math.PI * 440 * i) / rate);
      }
      const chunks: Int16Array[] = [];
      for (let i = 0; i < rate; i += 128) {
        const slice = full.subarray(i, Math.min(rate, i + 128));
        chunks.push(downsampleTo16kPCM([slice, slice], rate, state));
      }
      const totalOut = chunks.reduce((acc, c) => acc + c.length, 0);
      const expectedOut = Math.floor((rate * 16000) / rate);
      assert.ok(
        Math.abs(totalOut - expectedOut) <= 2,
        `rate=${rate}: totalOut=${totalOut}, want ~${expectedOut}`,
      );
      // Verify phase continuity across quantum boundaries (no click jumps).
      const merged = new Int16Array(totalOut);
      let off = 0;
      for (const c of chunks) {
        merged.set(c, off);
        off += c.length;
      }
      let maxJump = 0;
      for (let i = 1; i < merged.length; i++) {
        const d = Math.abs(merged[i] - merged[i - 1]);
        if (d > maxJump) maxJump = d;
      }
      // Ideal max step of a 440 Hz full-scale sine at 16 kHz is ~5662.
      assert.ok(maxJump < 6200, `rate=${rate}: maxJump=${maxJump} indicates quantum discontinuity`);
      assert.ok(pcmRms(merged) > 0.65 && pcmRms(merged) < 0.73);
    }
  });

  it("evaluates the production AudioWorklet resampler bit-for-bit against downsampleTo16kPCM", () => {
    type WorkletInstance = {
      port: {
        onmessage: ((e: { data: unknown }) => void) | null;
        postMessage: (data: unknown, transfer?: unknown[]) => void;
      };
      process: (inputs: Float32Array[][]) => boolean;
    };

    const runWorklet = (rate: number, quanta: Float32Array[][]) => {
      const frames: Int16Array[] = [];
      let sawDone = false;
      let registeredName = "";
      let ProcessorCtor: (new () => WorkletInstance) | null = null;

      class MockAudioWorkletProcessor {
        port: WorkletInstance["port"] = {
          onmessage: null,
          postMessage: (data: unknown) => {
            if (data === "done") {
              sawDone = true;
            } else if (data instanceof ArrayBuffer) {
              frames.push(new Int16Array(data));
            }
          },
        };
      }

      const registerProcessor = (name: string, ctor: new () => WorkletInstance) => {
        registeredName = name;
        ProcessorCtor = ctor;
      };

      // Execute the exact production AudioWorklet source string.
      const evalWorklet = new Function(
        "AudioWorkletProcessor",
        "registerProcessor",
        "sampleRate",
        WORKLET_PROCESSOR_SRC,
      );
      evalWorklet(MockAudioWorkletProcessor, registerProcessor, rate);

      assert.equal(registeredName, WORKLET_PROCESSOR_NAME);
      assert.ok(ProcessorCtor, "worklet must register a processor constructor");

      const proc = new (ProcessorCtor as new () => WorkletInstance)();
      for (const chans of quanta) {
        assert.equal(proc.process([chans]), true);
      }
      // Every intermediate frame before 'stop' must be exactly WORKLET_FRAME_SAMPLES.
      for (const f of frames) {
        assert.equal(f.length, WORKLET_FRAME_SAMPLES);
      }
      // Sending 'stop' must flush the remaining partial frame and emit 'done'.
      proc.port.onmessage?.({ data: "stop" });
      assert.equal(sawDone, true);
      // Subsequent process() calls after 'stop' must return false to terminate.
      assert.equal(proc.process([quanta[0]]), false);

      const total = frames.reduce((acc, f) => acc + f.length, 0);
      const merged = new Int16Array(total);
      let off = 0;
      for (const f of frames) {
        merged.set(f, off);
        off += f.length;
      }
      return merged;
    };

    // Cover downsampling (48k, 44.1k), passthrough (16k), and upsampling (8k),
    // including stereo downmix and non-multiple-of-640 tail flushing.
    for (const rate of [48000, 44100, 16000, 8000]) {
      const count = Math.floor(rate * 0.25); // 250 ms
      const left = new Float32Array(count);
      const right = new Float32Array(count);
      for (let i = 0; i < count; i++) {
        left[i] = Math.sin((2 * Math.PI * 440 * i) / rate) * 0.8;
        right[i] = Math.cos((2 * Math.PI * 220 * i) / rate) * 0.6;
      }
      const quanta: Float32Array[][] = [];
      const refState: { pos: number; tail?: Float32Array } = { pos: 0 };
      const refChunks: Int16Array[] = [];
      for (let i = 0; i < count; i += 128) {
        const l = left.subarray(i, Math.min(count, i + 128));
        const r = right.subarray(i, Math.min(count, i + 128));
        quanta.push([l, r]);
        refChunks.push(downsampleTo16kPCM([l, r], rate, refState));
      }
      const refTotal = refChunks.reduce((acc, c) => acc + c.length, 0);
      const refMerged = new Int16Array(refTotal);
      let off = 0;
      for (const c of refChunks) {
        refMerged.set(c, off);
        off += c.length;
      }

      const workletOut = runWorklet(rate, quanta);
      assert.deepEqual(
        workletOut,
        refMerged,
        `rate=${rate}: AudioWorklet output diverged from downsampleTo16kPCM`,
      );
    }
  });

  it("encodes valid 16 kHz mono RIFF WAV headers", () => {
    const chunk = new Int16Array([0, 1000, -1000, 32767]);
    const wav = encodeWav16k([chunk]);
    assert.equal(wav.length, 44 + 8);
    const view = new DataView(wav.buffer);
    assert.equal(String.fromCharCode(...wav.slice(0, 4)), "RIFF");
    assert.equal(String.fromCharCode(...wav.slice(8, 12)), "WAVE");
    assert.equal(view.getUint32(4, true), 36 + 8);
    assert.equal(view.getUint16(22, true), 1); // mono
    assert.equal(view.getUint32(24, true), 16000); // 16 kHz
    assert.equal(view.getUint32(40, true), 8); // data bytes
    assert.equal(view.getInt16(46, true), 1000);
    assert.equal(view.getInt16(48, true), -1000);
  });
});
