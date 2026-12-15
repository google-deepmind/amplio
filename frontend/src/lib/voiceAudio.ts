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

// Pure 16 kHz PCM resampling, WAV encoding, and AudioWorklet processor source
// for voice dictation. Kept separate from voiceText.ts so it stays inside the
// lazy-loaded recorder chunk and is directly Node-testable.

export const VOICE_SAMPLE_RATE = 16000;
export const WORKLET_PROCESSOR_NAME = "amplio-voice-processor";
export const WORKLET_FRAME_SAMPLES = 640; // 40 ms at 16 kHz

export interface ResampleState {
  pos: number;
  tail?: Float32Array;
}

/**
 * Downmixes multi-channel Float32 audio frames to mono and phase-continuously
 * resamples from `inputSampleRate` to 16 kHz Int16LE PCM, carrying unconsumed
 * boundary samples in `state.tail` so arbitrary block sizes (such as 128-sample
 * AudioWorklet quanta at 48 kHz or 44.1 kHz) lose zero samples.
 */
export function downsampleTo16kPCM(
  channels: readonly Float32Array[],
  inputSampleRate: number,
  state: ResampleState,
): Int16Array {
  if (channels.length === 0 || channels[0].length === 0 || inputSampleRate <= 0) {
    return new Int16Array(0);
  }
  const n = channels[0].length;
  let mono: Float32Array;
  if (channels.length === 1) {
    mono = channels[0];
  } else {
    mono = new Float32Array(n);
    const inv = 1 / channels.length;
    for (let c = 0; c < channels.length; c++) {
      const ch = channels[c];
      for (let i = 0; i < n; i++) mono[i] += ch[i] * inv;
    }
  }

  if (inputSampleRate === VOICE_SAMPLE_RATE) {
    const out = new Int16Array(n);
    for (let i = 0; i < n; i++) out[i] = floatToInt16(mono[i]);
    state.pos = 0;
    state.tail = undefined;
    return out;
  }

  // Prepend unconsumed boundary samples from the previous quantum.
  let buf: Float32Array;
  if (state.tail && state.tail.length > 0) {
    buf = new Float32Array(state.tail.length + n);
    buf.set(state.tail, 0);
    buf.set(mono, state.tail.length);
  } else {
    buf = mono;
  }

  const L = buf.length;
  const ratio = inputSampleRate / VOICE_SAMPLE_RATE;
  const outSamples: number[] = [];
  let pos = state.pos;

  if (ratio > 1) {
    // Boxcar averaging over each output sample window for lightweight anti-aliasing.
    while (pos + ratio <= L) {
      const start = Math.floor(pos);
      const end = Math.min(L, Math.floor(pos + ratio));
      let sum = 0;
      let count = 0;
      for (let i = start; i < end; i++) {
        sum += buf[i];
        count++;
      }
      outSamples.push(floatToInt16(count > 0 ? sum / count : buf[start]));
      pos += ratio;
    }
    const consumed = Math.floor(pos);
    state.tail = consumed < L ? buf.slice(consumed) : undefined;
    state.pos = pos - consumed;
  } else {
    // Linear interpolation for upsampling (< 16 kHz inputs); keep 1 tail sample
    // so i1 = i0 + 1 stays valid across block boundaries.
    while (pos + 1 < L) {
      const i0 = Math.floor(pos);
      const frac = pos - i0;
      outSamples.push(floatToInt16(buf[i0] * (1 - frac) + buf[i0 + 1] * frac));
      pos += ratio;
    }
    const consumed = Math.floor(pos);
    state.tail = consumed < L ? buf.slice(consumed) : undefined;
    state.pos = pos - consumed;
  }
  return Int16Array.from(outSamples);
}

function floatToInt16(x: number): number {
  const clamped = Math.max(-1, Math.min(1, x));
  return clamped < 0 ? Math.round(clamped * 0x8000) : Math.round(clamped * 0x7fff);
}

// Self-contained AudioWorklet processor source (evaluated in Blob scope, so no
// outer module references that minifiers could rename). Directly executed by
// unit tests in voiceText.test.ts and verified bit-for-bit against
// downsampleTo16kPCM.
export const WORKLET_PROCESSOR_SRC = `
class AmplioVoiceProcessor extends AudioWorkletProcessor {
  constructor() {
    super();
    this.targetRate = ${VOICE_SAMPLE_RATE};
    this.frameSize = ${WORKLET_FRAME_SAMPLES};
    this.pos = 0;
    this.tail = null;
    this.buf = new Int16Array(this.frameSize);
    this.filled = 0;
    this.stopped = false;
    this.port.onmessage = (e) => {
      if (e.data === 'stop') {
        this.stopped = true;
        if (this.filled > 0) {
          const tail = this.buf.slice(0, this.filled);
          this.port.postMessage(tail.buffer, [tail.buffer]);
          this.filled = 0;
        }
        this.port.postMessage('done');
      }
    };
  }
  pushSample(x) {
    const c = x < -1 ? -1 : x > 1 ? 1 : x;
    this.buf[this.filled++] = c < 0 ? Math.round(c * 0x8000) : Math.round(c * 0x7fff);
    if (this.filled >= this.frameSize) {
      const out = this.buf;
      this.buf = new Int16Array(this.frameSize);
      this.filled = 0;
      this.port.postMessage(out.buffer, [out.buffer]);
    }
  }
  process(inputs) {
    if (this.stopped) return false;
    const chans = inputs[0];
    if (!chans || chans.length === 0 || chans[0].length === 0) return true;
    const n = chans[0].length;
    let mono = chans[0];
    if (chans.length > 1) {
      mono = new Float32Array(n);
      const inv = 1 / chans.length;
      for (let c = 0; c < chans.length; c++) {
        const ch = chans[c];
        for (let i = 0; i < n; i++) mono[i] += ch[i] * inv;
      }
    }
    if (sampleRate === this.targetRate) {
      for (let i = 0; i < n; i++) this.pushSample(mono[i]);
      return true;
    }
    let src = mono;
    if (this.tail && this.tail.length > 0) {
      src = new Float32Array(this.tail.length + n);
      src.set(this.tail, 0);
      src.set(mono, this.tail.length);
    }
    const L = src.length;
    const ratio = sampleRate / this.targetRate;
    let pos = this.pos;
    if (ratio > 1) {
      while (pos + ratio <= L) {
        const start = Math.floor(pos);
        const end = Math.min(L, Math.floor(pos + ratio));
        let sum = 0, count = 0;
        for (let i = start; i < end; i++) { sum += src[i]; count++; }
        this.pushSample(count > 0 ? sum / count : src[start]);
        pos += ratio;
      }
      const consumed = Math.floor(pos);
      this.tail = consumed < L ? src.slice(consumed) : null;
      this.pos = pos - consumed;
    } else {
      while (pos + 1 < L) {
        const i0 = Math.floor(pos);
        const frac = pos - i0;
        this.pushSample(src[i0] * (1 - frac) + src[i0 + 1] * frac);
        pos += ratio;
      }
      const consumed = Math.floor(pos);
      this.tail = consumed < L ? src.slice(consumed) : null;
      this.pos = pos - consumed;
    }
    return true;
  }
}
registerProcessor('${WORKLET_PROCESSOR_NAME}', AmplioVoiceProcessor);
`;

/** Normalized RMS energy in [0, 1] for an Int16 PCM frame. */
export function pcmRms(samples: Int16Array): number {
  if (samples.length === 0) return 0;
  let sumSq = 0;
  for (let i = 0; i < samples.length; i++) {
    const v = samples[i] / 32768;
    sumSq += v * v;
  }
  return Math.sqrt(sumSq / samples.length);
}

/** Encodes 16 kHz mono Int16LE PCM chunks into a standard 44-byte-header WAV. */
export function encodeWav16k(chunks: readonly Int16Array[]): Uint8Array {
  let totalSamples = 0;
  for (const c of chunks) totalSamples += c.length;
  const dataBytes = totalSamples * 2;
  const buf = new ArrayBuffer(44 + dataBytes);
  const view = new DataView(buf);

  writeAscii(view, 0, "RIFF");
  view.setUint32(4, 36 + dataBytes, true);
  writeAscii(view, 8, "WAVE");
  writeAscii(view, 12, "fmt ");
  view.setUint32(16, 16, true); // PCM fmt chunk size
  view.setUint16(20, 1, true); // PCM format
  view.setUint16(22, 1, true); // mono
  view.setUint32(24, VOICE_SAMPLE_RATE, true);
  view.setUint32(28, VOICE_SAMPLE_RATE * 2, true); // byte rate
  view.setUint16(32, 2, true); // block align
  view.setUint16(34, 16, true); // bits per sample
  writeAscii(view, 36, "data");
  view.setUint32(40, dataBytes, true);

  let offset = 44;
  for (const c of chunks) {
    for (let i = 0; i < c.length; i++) {
      view.setInt16(offset, c[i], true);
      offset += 2;
    }
  }
  return new Uint8Array(buf);
}

function writeAscii(view: DataView, offset: number, s: string): void {
  for (let i = 0; i < s.length; i++) {
    view.setUint8(offset + i, s.charCodeAt(i));
  }
}
