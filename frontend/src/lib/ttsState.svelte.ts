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
import { newTTSAudioContext } from "#lib/webAudio.ts";

type TTSChunks = { player: TTSPlayer; SpeakBar: Component<{ key: string }> };

async function importTTSChunks(): Promise<TTSChunks> {
  const [playerMod, barMod] = await Promise.all([
    import("#lib/ttsPlayer.svelte.ts"),
    import("#lib/components/SpeakBar.svelte"),
  ]);
  return { player: playerMod.ttsPlayer, SpeakBar: barMod.default };
}

export class TTSController {
  player = $state<TTSPlayer | null>(null);
  SpeakBar = $state<Component<{ key: string }> | null>(null);
  // Why the player couldn't load for a message (by key): with no SpeakBar to
  // show it, the chat shows it in the bar's place.
  loadError = $state<{ key: string; message: string } | null>(null);
  #pendingKey = $state<string | null>(null);
  #loading: Promise<TTSPlayer> | null = null;
  #loadGen = 0;
  #importChunks: () => Promise<TTSChunks>;

  constructor(importChunks = importTTSChunks) {
    this.#importChunks = importChunks;
  }

  isActive(key: string): boolean {
    if (this.player) {
      return this.player.activeKey === key && this.player.status !== "idle";
    }
    return this.#pendingKey === key;
  }

  errorFor(key: string): string {
    return this.loadError?.key === key ? this.loadError.message : "";
  }

  clearError(): void {
    this.loadError = null;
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
    this.loadError = null;

    // Create & unlock AudioContext synchronously inside the user gesture so
    // Safari/iOS autoplay policy allows audio once the lazy chunk loads.
    const preCtx = newTTSAudioContext();
    if (preCtx?.state === "suspended") {
      void preCtx.resume().catch(() => {});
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
      .catch((err) => {
        // Typically a tab left open across a server upgrade: the old chunks
        // are gone. Listen again retries.
        if (gen === this.#loadGen) {
          this.#pendingKey = null;
          const why = err instanceof Error ? err.message : String(err);
          this.loadError = { key, message: `Couldn't load audio playback (${why}). Reload the page and try again.` };
        }
        if (preCtx && preCtx.state !== "closed") {
          void preCtx.close().catch(() => {});
        }
      });
  }

  stop(): void {
    this.#loadGen++;
    this.#pendingKey = null;
    this.loadError = null;
    this.player?.stop();
  }

  #load(): Promise<TTSPlayer> {
    if (this.player) return Promise.resolve(this.player);
    if (!this.#loading) {
      this.#loading = this.#importChunks()
        .then(({ player, SpeakBar }) => {
          this.SpeakBar = SpeakBar;
          this.player = player;
          return player;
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
