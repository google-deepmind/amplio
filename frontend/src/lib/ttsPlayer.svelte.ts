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

// Singleton Web Audio streaming player for per-response TTS playback
// (POST /api/voice/speak -> raw 24 kHz mono L16 PCM).
//
// Stores decoded Float32Array chunks for the active message so pause/resume,
// mid-sentence speed changes (1x / 1.25x / 1.5x / 1.75x), and LRU replays are
// instant and click-free without re-fetching from Vertex AI.

import { browser } from "$app/env";
import { serverSettings } from "#lib/serverSettings.svelte.ts";
import {
  CURATED_TTS_VOICES,
  TTSReplayCache,
  TTS_RATES,
  TTS_SAMPLE_RATE,
  decodePCM16LEChunk,
  slicePCMChunks,
  ttsCacheKey,
  type VoiceOption,
} from "#lib/ttsPcm.ts";

interface WebkitAudioWindow extends Window {
  webkitAudioContext?: typeof AudioContext;
}

export type TTSMode = "direct" | "brief";
export type TTSStatus = "idle" | "loading" | "playing" | "paused" | "error";

const RATE_STORAGE_KEY = "amplio-tts-rate";
const VOICE_STORAGE_KEY = "amplio-tts-voice";
const MODE_STORAGE_KEY = "amplio-tts-mode";
const SCHEDULE_LEAD_SEC = 0.025;

function readSavedRate(): number {
  if (!browser) return 1;
  const raw = Number(localStorage.getItem(RATE_STORAGE_KEY));
  return (TTS_RATES as readonly number[]).includes(raw) ? raw : 1;
}

function readSavedMode(): TTSMode {
  if (!browser) return "direct";
  const raw = localStorage.getItem(MODE_STORAGE_KEY);
  return raw === "brief" ? "brief" : "direct";
}

function readSavedVoice(): string {
  if (!browser) return "";
  return localStorage.getItem(VOICE_STORAGE_KEY) ?? "";
}

export class TTSPlayer {
  activeKey = $state<string | null>(null);
  status = $state<TTSStatus>("idle");
  mode = $state<TTSMode>(readSavedMode());
  rate = $state<number>(readSavedRate());
  voiceOverride = $state<string>(readSavedVoice());
  elapsedSec = $state(0);
  bufferedSec = $state(0);
  streaming = $state(false);
  error = $state("");

  // Effective voice: user choice if saved, else server default.
  voice = $derived(this.voiceOverride || serverSettings.voice.tts.voice || "Sulafat");

  // Voice picker menu: include server-configured or saved custom voices if absent.
  voiceOptions = $derived.by<VoiceOption[]>(() => {
    const out: VoiceOption[] = [...CURATED_TTS_VOICES];
    const extra: VoiceOption[] = [];
    const def = serverSettings.voice.tts.voice;
    if (def && !out.some((v) => v.id === def)) {
      extra.push({ id: def, label: `${def} · Default` });
    }
    const saved = this.voiceOverride;
    if (saved && !out.some((v) => v.id === saved) && !extra.some((v) => v.id === saved)) {
      extra.push({ id: saved, label: `${saved} · Custom` });
    }
    return [...extra, ...out];
  });

  #gen = 0;
  #activeText = "";
  #ctx: AudioContext | null = null;
  #abort: AbortController | null = null;
  #chunks: Float32Array[] = [];
  #totalSamples = 0;
  #scheduledSamples = 0;
  #playheadSamples = 0; // authoritative sample cursor when paused
  #anchorAudioTime = 0; // ctx.currentTime corresponding to #anchorSamples
  #anchorSamples = 0;
  #nextScheduleTime = 0;
  #streamDone = false;
  #activeNodes = new Set<AudioBufferSourceNode>();
  #clockTimer: ReturnType<typeof setInterval> | null = null;
  #cache = new TTSReplayCache();

  // Adopt an AudioContext created synchronously inside the first-click gesture
  // before the player chunk finished lazy-loading.
  adoptAudioContext(ctx: AudioContext | null | undefined) {
    if (!ctx || ctx.state === "closed") return;
    if (!this.#ctx || this.#ctx.state === "closed") {
      this.#ctx = ctx;
    } else if (this.#ctx !== ctx) {
      void ctx.close().catch(() => {});
    }
  }

  // Start playing `text` under `key`, or stop if `key` is already active.
  toggle(key: string, text: string) {
    if (this.activeKey === key && this.status !== "idle") {
      this.stop();
      return;
    }
    void this.play(key, text);
  }

  async play(key: string, text: string, modeOverride?: TTSMode, voiceOverride?: string) {
    if (!browser) return;
    const requestedMode = modeOverride ?? this.mode;
    const effectiveMode: TTSMode =
      requestedMode === "brief" && !serverSettings.voice.tts.brief ? "direct" : requestedMode;
    const effectiveVoice = voiceOverride ?? this.voice;

    this.#resetPlayback(false);
    const gen = ++this.#gen;
    this.activeKey = key;
    this.#activeText = text;
    this.mode = effectiveMode;
    this.error = "";
    this.elapsedSec = 0;
    this.bufferedSec = 0;

    // Ensure AudioContext is created/resumed synchronously within user gesture.
    const ctx = this.#ensureAudioContext();
    if (!ctx) {
      this.status = "error";
      this.error = "Audio playback is unavailable in this browser.";
      return;
    }
    if (ctx.state !== "closed") {
      void ctx.resume().catch(() => {});
    }

    // Instant replay from in-memory Int16 LRU cache ($0, 0ms).
    const cKey = ttsCacheKey(effectiveMode, effectiveVoice, text);
    const cached = this.#cache.get(cKey);
    if (cached && cached.length > 0) {
      this.#chunks = [cached];
      this.#totalSamples = cached.length;
      this.bufferedSec = cached.length / TTS_SAMPLE_RATE;
      this.#streamDone = true;
      this.streaming = false;
      this.status = "playing";
      this.#scheduleFrom(0, gen);
      this.#startClock(gen);
      return;
    }

    this.status = "loading";
    this.streaming = true;
    const ac = new AbortController();
    this.#abort = ac;

    try {
      const resp = await fetch("/api/voice/speak", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ text, mode: effectiveMode, voice: effectiveVoice }),
        signal: ac.signal,
      });
      if (gen !== this.#gen) return;
      if (!resp.ok) {
        let msg = `Playback failed (HTTP ${resp.status})`;
        try {
          const j = (await resp.json()) as { error?: string };
          if (j?.error) msg = j.error;
        } catch {
          // ignore parse errors
        }
        if (gen !== this.#gen) return;
        this.streaming = false;
        this.status = "error";
        this.error = msg;
        this.#suspendAudioContext();
        return;
      }
      if (!resp.body) {
        this.streaming = false;
        this.status = "error";
        this.error = "Empty audio stream from server.";
        this.#suspendAudioContext();
        return;
      }

      const reader = resp.body.getReader();
      let carry: number | null = null;
      let pendingSamples = 0;
      let pendingBufs: Float32Array[] = [];
      // Batch tiny network frames into ~120ms (~2880-sample) AudioBuffers to
      // avoid Web Audio scheduling overhead while keeping TTFA instant.
      const flushPending = (force: boolean) => {
        if (pendingBufs.length === 0) return;
        const threshold = this.#totalSamples === 0 ? 1200 : 2880; // 50ms first chunk, 120ms thereafter
        if (!force && pendingSamples < threshold) return;
        const merged =
          pendingBufs.length === 1 ? pendingBufs[0] : slicePCMChunks(pendingBufs, 0);
        pendingBufs = [];
        pendingSamples = 0;
        if (merged.length === 0) return;

        this.#chunks.push(merged);
        this.#totalSamples += merged.length;
        this.bufferedSec = this.#totalSamples / TTS_SAMPLE_RATE;

        if (this.status === "loading") {
          this.status = "playing";
          this.#scheduleFrom(0, gen);
          this.#startClock(gen);
        } else if (this.status === "playing") {
          this.#scheduleChunk(merged, gen);
        }
      };

      while (true) {
        const { value, done } = await reader.read();
        if (gen !== this.#gen) return;
        if (done) break;
        if (value && value.length > 0) {
          const decoded = decodePCM16LEChunk(value, carry);
          carry = decoded.carry;
          if (decoded.samples.length > 0) {
            pendingBufs.push(decoded.samples);
            pendingSamples += decoded.samples.length;
            flushPending(false);
          }
        }
      }
      if (gen !== this.#gen) return;
      flushPending(true);
      this.#streamDone = true;
      this.streaming = false;

      if (this.#totalSamples === 0) {
        this.status = "error";
        this.error = "Server returned empty audio.";
        this.#suspendAudioContext();
        return;
      }

      // Cache completed message audio for instant zero-cost replays.
      this.#cache.put(cKey, slicePCMChunks(this.#chunks, 0));

      // If playback already drained before EOF arrived, finish cleanly now.
      if (this.#currentStatus() === "playing" && this.#activeNodes.size === 0 && this.#scheduledSamples >= this.#totalSamples) {
        this.stop();
      }
    } catch (err) {
      if (gen !== this.#gen) return;
      if (err instanceof DOMException && err.name === "AbortError") return;
      this.#clearNodes();
      this.#stopClock();
      this.streaming = false;
      this.status = "error";
      this.error = err instanceof Error ? err.message : "Voice playback failed.";
      this.#suspendAudioContext();
    }
  }

  pause() {
    if (this.status !== "playing") return;
    this.#playheadSamples = this.#currentSamples();
    this.elapsedSec = this.#playheadSamples / TTS_SAMPLE_RATE;
    this.#clearNodes();
    this.#stopClock();
    this.status = "paused";
    this.#suspendAudioContext();
  }

  resume() {
    if (this.status !== "paused") return;
    const ctx = this.#ensureAudioContext();
    if (!ctx) return;
    if (ctx.state !== "closed") {
      void ctx.resume().catch(() => {});
    }
    const gen = this.#gen;
    this.status = "playing";
    this.#scheduleFrom(this.#playheadSamples, gen);
    this.#startClock(gen);
  }

  togglePause() {
    if (this.status === "playing") this.pause();
    else if (this.status === "paused") this.resume();
  }

  cycleRate() {
    const idx = (TTS_RATES as readonly number[]).indexOf(this.rate);
    const next = TTS_RATES[(idx + 1) % TTS_RATES.length];
    this.setRate(next);
  }

  setRate(nextRate: number) {
    if (!(TTS_RATES as readonly number[]).includes(nextRate)) return;
    const wasPlaying = this.status === "playing";
    const curSamples = wasPlaying ? this.#currentSamples() : this.#playheadSamples;
    this.rate = nextRate;
    if (browser) localStorage.setItem(RATE_STORAGE_KEY, String(nextRate));
    if (wasPlaying) {
      this.#clearNodes();
      this.#scheduleFrom(curSamples, this.#gen);
    }
  }

  setMode(nextMode: TTSMode) {
    if (nextMode === "brief" && !serverSettings.voice.tts.brief) return;
    if (this.mode === nextMode && this.status !== "error") return;
    this.mode = nextMode;
    if (browser) localStorage.setItem(MODE_STORAGE_KEY, nextMode);
    if (this.activeKey && this.#activeText) {
      void this.play(this.activeKey, this.#activeText, nextMode, this.voice);
    }
  }

  setVoice(nextVoice: string) {
    const clean = nextVoice.trim();
    if (!clean || clean === this.voice) return;
    this.voiceOverride = clean;
    if (browser) localStorage.setItem(VOICE_STORAGE_KEY, clean);
    if (this.activeKey && this.#activeText) {
      void this.play(this.activeKey, this.#activeText, this.mode, clean);
    }
  }

  retry() {
    if (this.activeKey && this.#activeText) {
      void this.play(this.activeKey, this.#activeText, this.mode, this.voice);
    }
  }

  stop() {
    this.#gen++;
    this.#resetPlayback(true);
  }

  #resetPlayback(clearKey: boolean) {
    this.#abort?.abort();
    this.#abort = null;
    this.#clearNodes();
    this.#stopClock();
    this.#chunks = [];
    this.#totalSamples = 0;
    this.#scheduledSamples = 0;
    this.#playheadSamples = 0;
    this.#anchorSamples = 0;
    this.#anchorAudioTime = 0;
    this.#nextScheduleTime = 0;
    this.#streamDone = false;
    this.streaming = false;
    this.elapsedSec = 0;
    this.bufferedSec = 0;
    if (clearKey) {
      this.activeKey = null;
      this.#activeText = "";
      this.status = "idle";
      this.error = "";
      this.#suspendAudioContext();
    }
  }

  #suspendAudioContext() {
    if (this.#ctx && this.#ctx.state !== "closed") {
      void this.#ctx.suspend().catch(() => {});
    }
  }

  #ensureAudioContext(): AudioContext | null {
    if (!browser) return null;
    if (!this.#ctx || this.#ctx.state === "closed") {
      const AC =
        window.AudioContext ?? (window as WebkitAudioWindow).webkitAudioContext;
      if (!AC) return null;
      try {
        this.#ctx = new AC({ sampleRate: TTS_SAMPLE_RATE });
      } catch {
        this.#ctx = new AC();
      }
    }
    return this.#ctx;
  }

  #currentStatus(): TTSStatus {
    return this.status;
  }

  #currentSamples(): number {
    if (!this.#ctx || this.status !== "playing") return this.#playheadSamples;
    const elapsedAudio = Math.max(0, this.#ctx.currentTime - this.#anchorAudioTime);
    const advanced = elapsedAudio * TTS_SAMPLE_RATE * this.rate;
    return Math.min(this.#totalSamples, Math.floor(this.#anchorSamples + advanced));
  }

  #scheduleFrom(startSample: number, gen: number) {
    if (!this.#ctx) return;
    const pcm = slicePCMChunks(this.#chunks, startSample);
    this.#anchorSamples = startSample;
    this.#anchorAudioTime = this.#ctx.currentTime + SCHEDULE_LEAD_SEC;
    this.#nextScheduleTime = this.#anchorAudioTime;
    this.#scheduledSamples = startSample;
    if (pcm.length > 0) {
      this.#scheduleChunk(pcm, gen);
    } else if (this.#streamDone) {
      this.stop();
    }
  }

  #scheduleChunk(samples: Float32Array, gen: number) {
    if (!this.#ctx || samples.length === 0) return;
    const buf = this.#ctx.createBuffer(1, samples.length, TTS_SAMPLE_RATE);
    buf.copyToChannel(new Float32Array(samples), 0);
    const src = this.#ctx.createBufferSource();
    src.buffer = buf;
    src.playbackRate.value = this.rate;
    src.connect(this.#ctx.destination);

    const now = this.#ctx.currentTime;
    let startAt = this.#nextScheduleTime;
    if (startAt < now + 0.005) {
      // Underrun recovery: re-anchor elapsed clock to actual audio start.
      startAt = now + SCHEDULE_LEAD_SEC;
      this.#anchorAudioTime = startAt;
      this.#anchorSamples = this.#scheduledSamples;
    }
    const wallDuration = samples.length / (TTS_SAMPLE_RATE * this.rate);
    this.#nextScheduleTime = startAt + wallDuration;
    this.#scheduledSamples += samples.length;

    this.#activeNodes.add(src);
    src.onended = () => {
      this.#activeNodes.delete(src);
      if (gen !== this.#gen || this.status !== "playing") return;
      if (this.#streamDone && this.#activeNodes.size === 0 && this.#scheduledSamples >= this.#totalSamples) {
        this.stop();
      }
    };
    src.start(startAt);
  }

  #clearNodes() {
    for (const node of this.#activeNodes) {
      node.onended = null;
      try {
        node.stop();
      } catch {
        // already stopped
      }
      try {
        node.disconnect();
      } catch {
        // ignore
      }
    }
    this.#activeNodes.clear();
  }

  #startClock(gen: number) {
    this.#stopClock();
    this.#clockTimer = setInterval(() => {
      if (gen !== this.#gen || this.status !== "playing") {
        this.#stopClock();
        return;
      }
      this.elapsedSec = this.#currentSamples() / TTS_SAMPLE_RATE;
    }, 200);
  }

  #stopClock() {
    if (this.#clockTimer) {
      clearInterval(this.#clockTimer);
      this.#clockTimer = null;
    }
  }
}

export const ttsPlayer = new TTSPlayer();
