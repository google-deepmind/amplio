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

// Lightweight reactive proxy so chat views do not bundle the Web Audio TTS
// engine or SpeakBar until the operator clicks Listen.

import type { Component } from "svelte";
import type { TTSPlayer } from "#lib/ttsPlayer.svelte.ts";

interface WebkitAudioWindow extends Window {
  webkitAudioContext?: typeof AudioContext;
}

class TTSController {
  player = $state<TTSPlayer | null>(null);
  SpeakBar = $state<Component<{ key: string }> | null>(null);
  #pendingKey = $state<string | null>(null);
  #loading: Promise<TTSPlayer> | null = null;
  #loadGen = 0;

  isActive(key: string): boolean {
    if (this.player) {
      return this.player.activeKey === key && this.player.status !== "idle";
    }
    return this.#pendingKey === key;
  }

  toggle(key: string, text: string): void {
    if (this.player) {
      this.player.toggle(key, text);
      return;
    }
    if (this.#pendingKey === key) {
      this.stop();
      return;
    }
    const gen = ++this.#loadGen;
    this.#pendingKey = key;

    // Create & unlock AudioContext synchronously inside the user gesture so
    // Safari/iOS autoplay policy allows audio once the lazy chunk loads.
    let preCtx: AudioContext | null = null;
    if (typeof window !== "undefined") {
      const AC =
        window.AudioContext ?? (window as WebkitAudioWindow).webkitAudioContext;
      if (AC) {
        try {
          preCtx = new AC({ sampleRate: 24000 });
        } catch {
          preCtx = new AC();
        }
        if (preCtx.state === "suspended") {
          void preCtx.resume().catch(() => {});
        }
      }
    }

    void this.#load()
      .then((p) => {
        if (gen !== this.#loadGen) {
          if (preCtx && preCtx.state !== "closed") {
            void preCtx.close().catch(() => {});
          }
          return;
        }
        this.#pendingKey = null;
        p.adoptAudioContext(preCtx);
        p.toggle(key, text);
      })
      .catch(() => {
        if (gen === this.#loadGen) {
          this.#pendingKey = null;
        }
        if (preCtx && preCtx.state !== "closed") {
          void preCtx.close().catch(() => {});
        }
      });
  }

  stop(): void {
    this.#loadGen++;
    this.#pendingKey = null;
    this.player?.stop();
  }

  #load(): Promise<TTSPlayer> {
    if (this.player) return Promise.resolve(this.player);
    if (!this.#loading) {
      this.#loading = Promise.all([
        import("#lib/ttsPlayer.svelte.ts"),
        import("#lib/components/SpeakBar.svelte"),
      ])
        .then(([playerMod, barMod]) => {
          this.SpeakBar = barMod.default;
          this.player = playerMod.ttsPlayer;
          return playerMod.ttsPlayer;
        })
        .catch((err) => {
          this.#loading = null;
          throw err;
        });
    }
    return this.#loading;
  }
}

export const tts = new TTSController();
