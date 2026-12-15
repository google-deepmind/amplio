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

import { test } from 'node:test';
import assert from 'node:assert/strict';
import { importRunes } from './testing/runes.ts';
import type * as TTSState from './ttsState.svelte.ts';
import type { TTSPlayer } from './ttsPlayer.svelte.ts';

const { TTSController } = await importRunes<typeof TTSState>(new URL('./ttsState.svelte.ts', import.meta.url));

const settle = () => new Promise((r) => setTimeout(r, 0));
const staleChunk = () => Promise.reject(new TypeError('Failed to fetch dynamically imported module: /_app/immutable/chunks/x.js'));

// A player that records what it was asked to play.
function fakePlayer(played: string[]): TTSPlayer {
	const p = {
		activeKey: null as string | null,
		status: 'idle',
		adoptAudioContext() {},
		toggle(key: string) {
			played.push(key);
			p.activeKey = key;
			p.status = 'playing';
		},
		stop() {}
	};
	return p as unknown as TTSPlayer;
}

test("a player chunk that won't load shows an error on that message, and Listen again retries", async () => {
	let loads = 0;
	const played: string[] = [];
	const tts = new TTSController(() => (++loads === 1 ? staleChunk() : Promise.resolve({ player: fakePlayer(played), SpeakBar: null as never })));

	tts.toggle('m1', 'hello');
	assert.equal(tts.isActive('m1'), true); // loading
	await settle();
	assert.equal(tts.isActive('m1'), false);
	assert.match(tts.errorFor('m1'), /Couldn't load audio playback \(Failed to fetch dynamically imported module.*\)\. Reload the page/);
	assert.equal(tts.errorFor('m2'), '');

	tts.toggle('m1', 'hello');
	assert.equal(tts.errorFor('m1'), '');
	await settle();
	assert.equal(loads, 2);
	assert.deepEqual(played, ['m1']);
	assert.equal(tts.isActive('m1'), true);
});

test('a load error goes away on dismiss and on stop (navigation), and a load stopped meanwhile shows none', async () => {
	const tts = new TTSController(staleChunk);
	tts.toggle('m1', 'hello');
	await settle();
	assert.notEqual(tts.errorFor('m1'), '');
	tts.clearError();
	assert.equal(tts.errorFor('m1'), '');

	tts.toggle('m1', 'hello');
	await settle();
	tts.stop();
	assert.equal(tts.errorFor('m1'), '');

	tts.toggle('m2', 'hi');
	tts.stop(); // left the page before the chunk failed
	await settle();
	assert.equal(tts.errorFor('m2'), '');
});
