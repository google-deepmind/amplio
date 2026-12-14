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
import { applyLiveFeed, prependOlderPage, SingleFlight, type ChatWindow } from './chatWindow.ts';
import type { ChatBubble, ChatFeed, PhaseCard } from './types.ts';

function msg(step: number, id = `e${step}`, completed = true): ChatBubble {
	return {
		event_id: id,
		kind: 'chatbot',
		content: `step ${step}`,
		step,
		created_at: '2026-01-01T00:00:00Z',
		tool_calls: [{ id: `tc-${step}`, name: 'bash', completed }]
	};
}

function feed(
	messages: ChatBubble[],
	opts: { hasMore?: boolean; nextBefore?: number; cards?: PhaseCard[] } = {}
): ChatFeed {
	return {
		messages,
		phase_cards: opts.cards ?? [],
		usage: null,
		has_more: opts.hasMore,
		next_before_step: opts.nextBefore
	};
}

test('applyLiveFeed: replaces tail when no older pages were loaded', () => {
	const init: ChatWindow = { messages: [], hasMore: false, nextBeforeStep: null, loadedOlder: false };
	const w1 = applyLiveFeed(init, feed([msg(10), msg(11)], { hasMore: true, nextBefore: 10 }));
	assert.deepEqual(w1.messages.map((m) => m.step), [10, 11]);
	assert.equal(w1.hasMore, true);
	assert.equal(w1.nextBeforeStep, 10);
	assert.equal(w1.loadedOlder, false);

	// Next live turn shifts tail window forward; without loadedOlder it slides cleanly.
	const w2 = applyLiveFeed(w1, feed([msg(11), msg(12)], { hasMore: true, nextBefore: 11 }));
	assert.deepEqual(w2.messages.map((m) => m.step), [11, 12]);
	assert.equal(w2.nextBeforeStep, 11);
});

test('applyLiveFeed: preserves loaded older pages and refreshes overlapping step', () => {
	const prev: ChatWindow = {
		messages: [msg(8), msg(9), msg(10, 'e10', false), msg(11)],
		hasMore: true,
		nextBeforeStep: 8,
		loadedOlder: true
	};
	// Fresh tail starts at step 10 with updated tool completion + new step 12.
	const next = applyLiveFeed(
		prev,
		feed([msg(10, 'e10', true), msg(11), msg(12)], { hasMore: true, nextBefore: 10 })
	);
	assert.deepEqual(next.messages.map((m) => m.step), [8, 9, 10, 11, 12]);
	assert.equal(next.messages[2].tool_calls[0].completed, true);
	assert.equal(next.hasMore, true);
	assert.equal(next.nextBeforeStep, 8);
	assert.equal(next.loadedOlder, true);
});

test('applyLiveFeed: drops older bubbles rolled into phase cards and clears hasMore at boundary', () => {
	const prev: ChatWindow = {
		messages: [msg(6), msg(7), msg(8), msg(9), msg(10)],
		hasMore: true,
		nextBeforeStep: 6,
		loadedOlder: true
	};
	const cards: PhaseCard[] = [{ start_step: 1, end_step: 7, title: 'P1', summary: 'done' }];
	const next = applyLiveFeed(prev, feed([msg(9), msg(10), msg(11)], { hasMore: true, nextBefore: 9, cards }));
	assert.deepEqual(next.messages.map((m) => m.step), [8, 9, 10, 11]);
	// nextBeforeStep was 6, so steps <= 5 are inside phase [1..7]: no more older messages.
	assert.equal(next.hasMore, false);
	assert.equal(next.nextBeforeStep, null);
});

test('applyLiveFeed: resets cleanly on a step gap instead of hiding missed steps', () => {
	const prev: ChatWindow = {
		messages: [msg(8), msg(9), msg(10)],
		hasMore: true,
		nextBeforeStep: 8,
		loadedOlder: true
	};
	const next = applyLiveFeed(prev, feed([msg(50), msg(51)], { hasMore: true, nextBefore: 50 }));
	assert.deepEqual(next.messages.map((m) => m.step), [50, 51]);
	assert.equal(next.hasMore, true);
	assert.equal(next.nextBeforeStep, 50);
	assert.equal(next.loadedOlder, false);
});

test('concurrent live refresh during loadOlder preserves boundary step without a hole', () => {
	const initial: ChatWindow = {
		messages: [msg(10), msg(11)],
		hasMore: true,
		nextBeforeStep: 10,
		loadedOlder: false
	};
	// User clicks Load older (before_step=10); meanwhile step 12 arrives and load() runs with preserveOlder=true.
	const afterLive = applyLiveFeed(
		initial,
		feed([msg(11), msg(12)], { hasMore: true, nextBefore: 11 }),
		true
	);
	assert.deepEqual(afterLive.messages.map((m) => m.step), [10, 11, 12]);
	assert.equal(afterLive.nextBeforeStep, 10);

	// Older page (steps 8..9) resolves and stitches cleanly onto step 10.
	const afterOlder = prependOlderPage(
		afterLive,
		feed([msg(8), msg(9)], { hasMore: true, nextBefore: 8 }),
		-1,
		10
	);
	assert.deepEqual(afterOlder.messages.map((m) => m.step), [8, 9, 10, 11, 12]);
	assert.equal(afterOlder.nextBeforeStep, 8);
});

test('prependOlderPage: discards stale page after a gap reset and filters rolled-up phases', () => {
	// Case 1: reconnect jumped window to [50, 51] while before_step=10 was in flight.
	const jumped: ChatWindow = {
		messages: [msg(50), msg(51)],
		hasMore: true,
		nextBeforeStep: 50,
		loadedOlder: false
	};
	const ignored = prependOlderPage(jumped, feed([msg(8), msg(9)], { hasMore: true, nextBefore: 8 }), -1, 10);
	assert.equal(ignored, jumped);

	// Case 2: phase boundary closed through step 8 while before_step=10 was in flight.
	const current: ChatWindow = {
		messages: [msg(10), msg(11)],
		hasMore: true,
		nextBeforeStep: 10,
		loadedOlder: false
	};
	const trimmed = prependOlderPage(current, feed([msg(8), msg(9)], { hasMore: true, nextBefore: 8 }), 8, 10);
	assert.deepEqual(trimmed.messages.map((m) => m.step), [9, 10, 11]);
	assert.equal(trimmed.hasMore, false);
	assert.equal(trimmed.nextBeforeStep, null);
});

function deferred() {
	let resolve!: () => void;
	const promise = new Promise<void>((r) => {
		resolve = r;
	});
	return { promise, resolve };
}

test('SingleFlight: serializes overlapping triggers, applies first response, and coalesces trailing reruns', async () => {
	const sf = new SingleFlight();
	const gates = [deferred(), deferred()];
	const started: number[] = [];
	const applied: number[] = [];

	const makeLoad = (idx: number) => async (gen: number) => {
		started.push(idx);
		await gates[idx].promise;
		if (sf.isCurrent(gen)) applied.push(idx);
	};

	// Simulate initial $effect load followed 1ms later by SSE refetch_all + two bumps.
	const p1 = sf.trigger(makeLoad(0));
	const p2 = sf.trigger(makeLoad(1));
	const p3 = sf.trigger(makeLoad(1));
	assert.equal(p2, p1);
	assert.equal(p3, p1);
	// Only one request is in flight — no parallel duplicate GET.
	assert.deepEqual(started, [0]);

	// First request succeeds and MUST be applied immediately even though trailing rerun is queued.
	gates[0].resolve();
	await Promise.resolve();
	await Promise.resolve();
	assert.deepEqual(applied, [0]);
	// Trailing rerun starts only after the first finishes (coalesced to one).
	assert.deepEqual(started, [0, 1]);

	gates[1].resolve();
	await p1;
	assert.deepEqual(applied, [0, 1]);
	assert.deepEqual(started, [0, 1]);
});

test('SingleFlight: reset invalidates outgoing load without clobbering new generation', async () => {
	const sf = new SingleFlight();
	const runA = deferred();
	const runB = deferred();
	const applied: string[] = [];
	let startedB = 0;

	void sf.trigger(async (gen) => {
		await runA.promise;
		if (sf.isCurrent(gen)) applied.push('A');
	});
	// Queue a trailing rerun on run A that reset() must cancel.
	void sf.trigger(async () => {
		applied.push('A-trailing');
	});

	// Switch to run B while run A is still in flight.
	sf.reset();
	const pB = sf.trigger(async (gen) => {
		startedB++;
		await runB.promise;
		if (sf.isCurrent(gen)) applied.push('B');
	});

	// Run A settles late: must be ignored AND must not clear run B's in-flight lock.
	runA.resolve();
	await Promise.resolve();
	await Promise.resolve();
	assert.equal(applied.length, 0);

	// Triggering on run B while run B is still in flight must still serialize (not start a 2nd parallel call).
	let trailingB = 0;
	void sf.trigger(async (gen) => {
		trailingB++;
		if (sf.isCurrent(gen)) applied.push('B-trailing');
	});
	assert.equal(startedB, 1);
	assert.equal(trailingB, 0);

	runB.resolve();
	await pB;
	assert.deepEqual(applied, ['B', 'B-trailing']);
	assert.equal(trailingB, 1);
});
