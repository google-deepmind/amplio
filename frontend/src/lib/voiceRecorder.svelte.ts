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

import { api, errorText, voiceLiveUrl } from "#lib/api.ts";
import { serverSettings } from "#lib/serverSettings.svelte.ts";
import {
  VOICE_SAMPLE_RATE,
  WORKLET_PROCESSOR_NAME,
  WORKLET_PROCESSOR_SRC,
  type ResampleState,
  downsampleTo16kPCM,
  encodeWav16k,
  pcmRms,
} from "#lib/voiceAudio.ts";
import { sanitizeTranscript, transcriptSeparator } from "#lib/voiceText.ts";

interface WebkitAudioWindow extends Window {
  webkitAudioContext?: typeof AudioContext;
}

export type VoiceState = "idle" | "connecting" | "recording" | "finalizing";

const MAX_DURATION_MS = 5 * 60 * 1000;
const MAX_PCM_SAMPLES = (MAX_DURATION_MS / 1000) * VOICE_SAMPLE_RATE;
const SPEECH_RMS_THRESHOLD = 0.006;
const STOP_TAIL_MS = 350;
const RECENT_SPEECH_WINDOW_MS = 500;
const LIVE_FINALIZE_TIMEOUT_MS = 12_000;
const HFP_RETRY_DELAY_MS = 150;

let activeRecorder: VoiceRecorder | null = null;

function formatMicError(err: unknown): string {
  const name = (err as { name?: string })?.name ?? "";
  switch (name) {
    case "NotAllowedError":
    case "PermissionDeniedError":
      return "Microphone access is blocked in this browser. Allow microphone permission and try again.";
    case "NotFoundError":
    case "DevicesNotFoundError":
      return "No microphone was found on this device.";
    case "NotReadableError":
    case "TrackStartError":
      return "Microphone is busy or unavailable in another app.";
    default:
      return err instanceof Error ? err.message : String(err);
  }
}

async function openMicStream(): Promise<MediaStream> {
  const constraints: MediaStreamConstraints = {
    audio: {
      channelCount: 1,
      echoCancellation: true,
      noiseSuppression: true,
      autoGainControl: true,
    },
  };
  try {
    return await navigator.mediaDevices.getUserMedia(constraints);
  } catch (err) {
    const name = (err as { name?: string })?.name ?? "";
    // Retry once after 150 ms for Bluetooth HFP wake / transient contention.
    if (name === "NotReadableError" || name === "AbortError") {
      await new Promise((r) => setTimeout(r, HFP_RETRY_DELAY_MS));
      return await navigator.mediaDevices.getUserMedia(constraints);
    }
    throw err;
  }
}

/**
 * VoiceRecorder owns one composer's speech-to-text session: captures 16 kHz
 * mono PCM in the browser, streams live over WS /api/voice/live when enabled,
 * and transparently falls back to POST /api/voice/transcribe with the buffered
 * WAV if WebSocket setup fails or drops mid-utterance.
 */
export class VoiceRecorder {
  state = $state<VoiceState>("idle");
  interim = $state("");
  level = $state(0);
  elapsedMs = $state(0);
  error = $state("");
  liveConnected = $state(false);

  get active(): boolean {
    return this.state !== "idle";
  }

  #gen = 0;
  #onFinal: ((text: string) => void) | null = null;
  #stream: MediaStream | null = null;
  #audioCtx: AudioContext | null = null;
  #workletNode: AudioWorkletNode | null = null;
  #scriptNode: ScriptProcessorNode | null = null;
  #ws: WebSocket | null = null;
  #wsReady = false;
  #wsFailed = false;
  #wsPending: Int16Array[] = [];
  #liveFinal = "";
  #liveDone = false;
  #liveDoneResolve: (() => void) | null = null;
  #liveDonePromise: Promise<void> | null = null;
  #abortFetch: AbortController | null = null;
  #timer: ReturnType<typeof setInterval> | null = null;
  #startedAt = 0;

  #pcmChunks: Int16Array[] = [];
  #totalSamples = 0;
  #speechFrames = 0;
  #maxRms = 0;
  #lastSpeechAt = 0;

  clearError() {
    this.error = "";
  }

  async toggle(onFinal: (text: string) => void): Promise<void> {
    if (this.state === "idle") {
      await this.start(onFinal);
    } else if (this.state === "connecting") {
      this.cancel();
    } else if (this.state === "recording") {
      await this.stop();
    }
  }

  async start(onFinal: (text: string) => void): Promise<void> {
    if (activeRecorder && activeRecorder !== this) {
      activeRecorder.cancel();
    }
    this.cancel();

    if (typeof window === "undefined") return;
    if (!window.isSecureContext || !navigator.mediaDevices?.getUserMedia) {
      this.error =
        "Voice input requires HTTPS or http://localhost (for example via SSH port forwarding).";
      return;
    }

    const gen = ++this.#gen;
    activeRecorder = this;
    this.#onFinal = onFinal;
    this.state = "connecting";
    this.interim = "";
    this.level = 0;
    this.elapsedMs = 0;
    this.error = "";
    this.liveConnected = false;
    this.#resetBuffers();

    let stream: MediaStream;
    try {
      stream = await openMicStream();
    } catch (err) {
      if (gen !== this.#gen) return;
      this.error = formatMicError(err);
      this.state = "idle";
      if (activeRecorder === this) activeRecorder = null;
      return;
    }
    if (gen !== this.#gen) {
      stream.getTracks().forEach((t) => t.stop());
      return;
    }
    this.#stream = stream;

    // If the user unplugs the mic or revokes permission mid-recording, stop and
    // transcribe whatever was captured rather than losing it.
    for (const track of stream.getAudioTracks()) {
      track.addEventListener("ended", () => {
        if (gen === this.#gen && this.state === "recording") {
          void this.stop();
        }
      });
    }

    try {
      await this.#startAudioGraph(stream, gen);
    } catch (err) {
      if (gen !== this.#gen) return;
      this.#teardownAudio();
      this.error = formatMicError(err);
      this.state = "idle";
      if (activeRecorder === this) activeRecorder = null;
      return;
    }
    if (gen !== this.#gen) return;

    if (serverSettings.voice.live) {
      this.#openLiveWS(gen);
    }

    this.#startedAt = Date.now();
    this.state = "recording";
    this.#timer = setInterval(() => {
      if (gen !== this.#gen || this.state !== "recording") return;
      this.elapsedMs = Date.now() - this.#startedAt;
      if (this.elapsedMs >= MAX_DURATION_MS) {
        void this.stop();
      }
    }, 250);
  }

  async stop(): Promise<void> {
    if (this.state === "connecting") {
      this.cancel();
      return;
    }
    if (this.state !== "recording") return;
    const gen = this.#gen;
    const onFinal = this.#onFinal;
    this.state = "finalizing";
    this.#stopTimer();

    // Keep the mic open briefly when speech just occurred so trailing words in
    // OS / Bluetooth audio buffers are not clipped.
    if (this.#lastSpeechAt > 0 && Date.now() - this.#lastSpeechAt < RECENT_SPEECH_WINDOW_MS) {
      await new Promise((r) => setTimeout(r, STOP_TAIL_MS));
      if (gen !== this.#gen) return;
    }

    // Flush the worklet's partial frame, then release the microphone immediately
    // so the browser recording indicator clears while transcription finishes.
    await this.#flushWorklet();
    if (gen !== this.#gen) return;
    this.#teardownAudio();

    const chunks = this.#pcmChunks;
    const totalSamples = this.#totalSamples;
    const heardSpeech = this.#speechFrames >= 2;
    const maxRms = this.#maxRms;

    try {
      let transcript = "";

      // 1. Primary path: finish the live WebSocket session if healthy. Accept
      // #liveFinal only when the server confirmed turn completion ("done")
      // without error so a mid-utterance drop never inserts truncated text.
      if (this.#ws && this.#wsReady && !this.#wsFailed && this.#ws.readyState === WebSocket.OPEN) {
        try {
          this.#ws.send(JSON.stringify({ type: "stop" }));
          await this.#waitForLiveDone(LIVE_FINALIZE_TIMEOUT_MS);
        } catch {
          this.#wsFailed = true;
        }
        if (gen !== this.#gen) return;
        if (this.#liveDone && !this.#wsFailed && this.#liveFinal) {
          transcript = this.#liveFinal;
        }
      }
      this.#closeWS(false);

      // Pure digital silence (muted mic) needs no unary upload.
      const digitalSilence = maxRms < 1e-5 && totalSamples >= VOICE_SAMPLE_RATE;

      // 2. Automatic fallback: if live was off, failed to connect, dropped, or
      // returned empty despite captured audio, transcribe the buffered WAV via
      // unary POST /api/voice/transcribe so zero dictation is ever lost.
      if (!transcript && totalSamples > 0 && !digitalSilence) {
        const wav = encodeWav16k(chunks);
        const blob = new Blob([wav.buffer as ArrayBuffer], { type: "audio/wav" });
        const ac = new AbortController();
        this.#abortFetch = ac;
        const res = await api.transcribeVoice(blob, {
          nonSilent: heardSpeech,
          signal: ac.signal,
        });
        if (gen !== this.#gen) return;
        transcript = sanitizeTranscript(res.text || "");
      }

      if (transcript) {
        onFinal?.(transcript);
      } else if (digitalSilence) {
        this.error = "No microphone audio detected — check if your mic is muted.";
      } else {
        this.error = "No speech detected. Try again.";
      }
    } catch (err) {
      if (gen !== this.#gen) return;
      if ((err as { name?: string })?.name === "AbortError") return;
      // Preserve errorText's empty-string suppression for unreachable errors
      // (already surfaced by the global ServerStatusBanner).
      this.error = errorText(err);
    } finally {
      if (gen === this.#gen) {
        this.#resetBuffers();
        this.#abortFetch = null;
        this.interim = "";
        this.level = 0;
        this.liveConnected = false;
        this.state = "idle";
        if (activeRecorder === this) activeRecorder = null;
      }
    }
  }

  cancel(): void {
    this.#gen++;
    this.#stopTimer();
    this.#abortFetch?.abort();
    this.#abortFetch = null;
    this.#closeWS(true);
    this.#teardownAudio();
    this.#resetBuffers();
    this.#onFinal = null;
    this.interim = "";
    this.error = "";
    this.level = 0;
    this.elapsedMs = 0;
    this.liveConnected = false;
    this.state = "idle";
    if (activeRecorder === this) activeRecorder = null;
  }

  destroy(): void {
    this.cancel();
  }

  #resetBuffers() {
    this.#pcmChunks = [];
    this.#totalSamples = 0;
    this.#speechFrames = 0;
    this.#maxRms = 0;
    this.#lastSpeechAt = 0;
    this.#wsReady = false;
    this.#wsFailed = false;
    this.#wsPending = [];
    this.#liveFinal = "";
    this.#liveDone = false;
    this.#liveDoneResolve = null;
    this.#liveDonePromise = null;
  }

  #stopTimer() {
    if (this.#timer) {
      clearInterval(this.#timer);
      this.#timer = null;
    }
  }

  #onPCMChunk(chunk: Int16Array, gen: number) {
    if (gen !== this.#gen || chunk.length === 0) return;
    const rms = pcmRms(chunk);
    if (rms > this.#maxRms) this.#maxRms = rms;
    // Smooth the visual meter while keeping it responsive.
    this.level = Math.min(1, Math.max(rms * 4, this.level * 0.65));
    if (rms >= SPEECH_RMS_THRESHOLD) {
      this.#speechFrames++;
      this.#lastSpeechAt = Date.now();
    }

    if (this.#totalSamples < MAX_PCM_SAMPLES) {
      this.#pcmChunks.push(chunk);
      this.#totalSamples += chunk.length;
    }
    if (this.#totalSamples >= MAX_PCM_SAMPLES && this.state === "recording") {
      void this.stop();
      return;
    }

    if (this.#ws && !this.#wsFailed) {
      if (this.#wsReady && this.#ws.readyState === WebSocket.OPEN) {
        try {
          this.#ws.send(new Uint8Array(chunk.buffer as ArrayBuffer, chunk.byteOffset, chunk.byteLength));
        } catch {
          this.#wsFailed = true;
          this.liveConnected = false;
          this.#closeWS(false);
        }
      } else if (this.#wsPending.length < 250) {
        this.#wsPending.push(chunk);
      } else {
        // Pending queue overflowed before WS setup completed; close live WS so
        // stop() transcribes the complete buffered WAV via unary fallback.
        this.#wsFailed = true;
        this.liveConnected = false;
        this.#wsPending = [];
        this.#closeWS(false);
      }
    }
  }

  async #startAudioGraph(stream: MediaStream, gen: number): Promise<void> {
    const AudioCtx =
      window.AudioContext ?? (window as WebkitAudioWindow).webkitAudioContext;
    if (!AudioCtx) {
      throw new Error("Web Audio API is unavailable in this browser.");
    }
    const trackRate = stream.getAudioTracks()[0]?.getSettings?.().sampleRate;
    const ctx = new AudioCtx(
      trackRate && trackRate >= 8000 ? { sampleRate: trackRate } : undefined,
    );
    this.#audioCtx = ctx;
    if (ctx.state === "suspended") {
      await ctx.resume();
      if (gen !== this.#gen) return;
    }
    const source = ctx.createMediaStreamSource(stream);
    const mute = ctx.createGain();
    mute.gain.value = 0;

    // Prefer AudioWorklet (off main thread); fall back to ScriptProcessorNode if
    // Blob worklets are blocked by CSP or unsupported.
    if (ctx.audioWorklet) {
      const blobUrl = URL.createObjectURL(
        new Blob([WORKLET_PROCESSOR_SRC], { type: "application/javascript" }),
      );
      try {
        await ctx.audioWorklet.addModule(blobUrl);
        if (gen !== this.#gen) return;
        const node = new AudioWorkletNode(ctx, WORKLET_PROCESSOR_NAME, {
          numberOfInputs: 1,
          numberOfOutputs: 1,
          channelCountMode: "max",
        });
        node.port.onmessage = (e: MessageEvent) => {
          if (e.data instanceof ArrayBuffer) {
            this.#onPCMChunk(new Int16Array(e.data), gen);
          }
        };
        source.connect(node);
        node.connect(mute);
        mute.connect(ctx.destination);
        this.#workletNode = node;
        return;
      } catch {
        // Fall through to ScriptProcessorNode.
      } finally {
        URL.revokeObjectURL(blobUrl);
      }
      if (gen !== this.#gen) return;
    }

    const bufSize = ctx.sampleRate > 32000 ? 4096 : ctx.sampleRate > 16000 ? 2048 : 1024;
    const sp = ctx.createScriptProcessor(bufSize, 1, 1);
    const resampleState: ResampleState = { pos: 0 };
    sp.onaudioprocess = (ev) => {
      const chs: Float32Array[] = [];
      for (let c = 0; c < ev.inputBuffer.numberOfChannels; c++) {
        chs.push(ev.inputBuffer.getChannelData(c));
      }
      const pcm = downsampleTo16kPCM(chs, ev.inputBuffer.sampleRate, resampleState);
      this.#onPCMChunk(pcm, gen);
    };
    source.connect(sp);
    sp.connect(mute);
    mute.connect(ctx.destination);
    this.#scriptNode = sp;
  }

  #flushWorklet(): Promise<void> {
    const node = this.#workletNode;
    if (!node) return Promise.resolve();
    return new Promise((resolve) => {
      let settled = false;
      const done = () => {
        if (settled) return;
        settled = true;
        resolve();
      };
      const prev = node.port.onmessage;
      node.port.onmessage = (e: MessageEvent) => {
        if (e.data === "done") {
          done();
          return;
        }
        prev?.call(node.port, e);
      };
      try {
        node.port.postMessage("stop");
      } catch {
        done();
        return;
      }
      setTimeout(done, 200);
    });
  }

  #teardownAudio() {
    if (this.#workletNode) {
      try {
        this.#workletNode.port.onmessage = null;
        this.#workletNode.disconnect();
      } catch {
        // ignore
      }
      this.#workletNode = null;
    }
    if (this.#scriptNode) {
      try {
        this.#scriptNode.onaudioprocess = null;
        this.#scriptNode.disconnect();
      } catch {
        // ignore
      }
      this.#scriptNode = null;
    }
    if (this.#audioCtx) {
      void this.#audioCtx.close().catch(() => {});
      this.#audioCtx = null;
    }
    if (this.#stream) {
      this.#stream.getTracks().forEach((t) => t.stop());
      this.#stream = null;
    }
  }

  #openLiveWS(gen: number) {
    this.#liveDonePromise = new Promise((resolve) => {
      this.#liveDoneResolve = resolve;
    });
    let ws: WebSocket;
    try {
      ws = new WebSocket(voiceLiveUrl());
    } catch {
      this.#wsFailed = true;
      return;
    }
    ws.binaryType = "arraybuffer";
    this.#ws = ws;

    ws.onmessage = (ev) => {
      if (gen !== this.#gen || typeof ev.data !== "string") return;
      let msg: { type?: string; text?: string; error?: string };
      try {
        msg = JSON.parse(ev.data);
      } catch {
        return;
      }
      switch (msg.type) {
        case "ready":
          this.#wsReady = true;
          this.liveConnected = true;
          for (const pending of this.#wsPending) {
            if (ws.readyState === WebSocket.OPEN) {
              try {
                ws.send(new Uint8Array(pending.buffer as ArrayBuffer, pending.byteOffset, pending.byteLength));
              } catch {
                this.#wsFailed = true;
                this.liveConnected = false;
                break;
              }
            }
          }
          this.#wsPending = [];
          break;
        case "interim":
          if (msg.text) {
            const clean = sanitizeTranscript(msg.text);
            if (serverSettings.voice.mode === "verbatim" && this.#liveFinal) {
              this.interim = this.#liveFinal + transcriptSeparator(this.#liveFinal, clean) + clean;
            } else {
              this.interim = clean;
            }
          }
          break;
        case "final":
          if (msg.text) {
            const clean = sanitizeTranscript(msg.text);
            if (serverSettings.voice.mode === "verbatim" && this.#liveFinal) {
              this.#liveFinal = this.#liveFinal + transcriptSeparator(this.#liveFinal, clean) + clean;
            } else {
              this.#liveFinal = clean;
            }
            this.interim = this.#liveFinal;
          }
          break;
        case "done":
          if (this.state === "finalizing") {
            this.#liveDone = true;
          }
          this.#liveDoneResolve?.();
          break;
        case "error":
          // Degrade gracefully: release server WS immediately, keep recording
          // locally, and fall back to unary WAV on stop.
          this.#wsFailed = true;
          this.liveConnected = false;
          this.#wsPending = [];
          this.#closeWS(false);
          this.#liveDoneResolve?.();
          break;
      }
    };

    ws.onerror = () => {
      if (gen !== this.#gen) return;
      this.#wsFailed = true;
      this.liveConnected = false;
      this.#wsPending = [];
      this.#closeWS(false);
      this.#liveDoneResolve?.();
    };

    ws.onclose = () => {
      if (gen !== this.#gen) return;
      if (!this.#liveDone) {
        this.#wsFailed = true;
      }
      this.liveConnected = false;
      this.#wsPending = [];
      this.#liveDoneResolve?.();
    };
  }

  #waitForLiveDone(timeoutMs: number): Promise<void> {
    const p = this.#liveDonePromise;
    if (!p) return Promise.resolve();
    return Promise.race([
      p,
      new Promise<void>((resolve) => setTimeout(resolve, timeoutMs)),
    ]);
  }

  #closeWS(sendCancel: boolean) {
    const ws = this.#ws;
    if (!ws) return;
    this.#ws = null;
    ws.onmessage = null;
    ws.onerror = null;
    ws.onclose = null;
    if (sendCancel && ws.readyState === WebSocket.OPEN) {
      try {
        ws.send(JSON.stringify({ type: "cancel" }));
      } catch {
        // ignore
      }
    }
    try {
      ws.close();
    } catch {
      // ignore
    }
  }
}
