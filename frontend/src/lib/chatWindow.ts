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

import type { ChatBubble, ChatFeed, PhaseCard } from './types.ts';

// Pure state transitions for the live chat's tail-paginated transcript window.
// Keeping these free of DOM/Svelte state makes the merge invariants (no missing
// steps under concurrent reloads, phase rollups pruning older bubbles, gap
// resets) directly unit-testable.
export interface ChatWindow {
	messages: ChatBubble[];
	hasMore: boolean;
	nextBeforeStep: number | null;
	loadedOlder: boolean;
}

export function phaseBoundaryOf(phaseCards: PhaseCard[]): number {
	return phaseCards.length ? phaseCards[phaseCards.length - 1].end_step : -1;
}

// applyLiveFeed folds a fresh tail-window /chat response into the current
// window. When the operator hasn't expanded older pages (and isn't in the
// middle of loading one), the fresh tail replaces the list verbatim. Otherwise
// older loaded steps above the current phase boundary are preserved in front of
// the fresh tail, unless a step gap forced a reset to avoid silently hiding
// missed turns.
export function applyLiveFeed(
	prev: ChatWindow,
	feed: ChatFeed,
	preserveOlder = prev.loadedOlder
): ChatWindow {
	const reset = (): ChatWindow => ({
		messages: feed.messages,
		hasMore: feed.has_more === true,
		nextBeforeStep: feed.next_before_step ?? null,
		loadedOlder: false
	});

	if (!preserveOlder || prev.messages.length === 0 || feed.messages.length === 0) {
		return reset();
	}

	const phaseBoundary = phaseBoundaryOf(feed.phase_cards);
	const freshMinStep = feed.messages[0].step;
	const prevMaxStep = prev.messages[prev.messages.length - 1].step;
	if (freshMinStep > prevMaxStep + 1) {
		return reset();
	}

	const freshIds = new Set(feed.messages.map((m) => m.event_id));
	const prefix = prev.messages.filter(
		(m) => m.step > phaseBoundary && m.step < freshMinStep && !freshIds.has(m.event_id)
	);
	if (prefix.length === 0) {
		return reset();
	}

	let hasMore = prev.hasMore;
	let nextBeforeStep = prev.nextBeforeStep;
	if (nextBeforeStep !== null && nextBeforeStep - 1 <= phaseBoundary) {
		hasMore = false;
		nextBeforeStep = null;
	}
	return {
		messages: [...prefix, ...feed.messages],
		hasMore,
		nextBeforeStep,
		loadedOlder: prev.loadedOlder || prefix.length > 0
	};
}

// prependOlderPage attaches a ?before_step=N page above the current window.
// Discards stale responses if a concurrent reconnect reset moved the window
// past requestedBeforeStep, and trims steps already rolled into phase cards.
export function prependOlderPage(
	prev: ChatWindow,
	older: ChatFeed,
	phaseBoundary: number,
	requestedBeforeStep: number
): ChatWindow {
	if (prev.messages.length > 0 && prev.messages[0].step > requestedBeforeStep) {
		return prev;
	}
	const seen = new Set(prev.messages.map((m) => m.event_id));
	const fresh = older.messages.filter(
		(m) => m.step > phaseBoundary && !seen.has(m.event_id)
	);
	const messages = fresh.length > 0 ? [...fresh, ...prev.messages] : prev.messages;
	const loadedOlder = prev.loadedOlder || fresh.length > 0;
	let hasMore = older.has_more === true;
	let nextBeforeStep = older.next_before_step ?? null;
	if (nextBeforeStep !== null && nextBeforeStep - 1 <= phaseBoundary) {
		hasMore = false;
		nextBeforeStep = null;
	}
	return { messages, hasMore, nextBeforeStep, loadedOlder };
}

// SingleFlight serializes reloads so at most one request is in flight per
// generation. Triggers that arrive while a load is running set `dirty` and
// coalesce into one trailing reload after the active request settles — so a
// valid response is never discarded just because a second trigger (e.g. SSE's
// refetch_all 1 ms after initial mount) fired, and HTTP/1.1 connection slots
// are not wasted on parallel identical GETs.
//
// Calling reset() (e.g. on run/session switch or unmount) advances the
// generation, drops any queued trailing reload, and prevents an outgoing
// request's settlement from interfering with the new generation.
export class SingleFlight {
	#gen = 0;
	#running = false;
	#inFlight: Promise<void> | null = null;
	#dirty = false;
	#pendingFn: (() => Promise<void>) | null = null;

	isCurrent(gen: number): boolean {
		return gen === this.#gen;
	}

	reset(): void {
		this.#gen++;
		this.#running = false;
		this.#inFlight = null;
		this.#dirty = false;
		this.#pendingFn = null;
	}

	trigger(run: (gen: number) => Promise<void>): Promise<void> {
		const gen = this.#gen;
		if (this.#running) {
			this.#dirty = true;
			this.#pendingFn = () => run(gen);
			return this.#inFlight!;
		}
		this.#running = true;
		const p = this.#drain(gen, () => run(gen));
		this.#inFlight = p;
		return p;
	}

	async #drain(gen: number, first: () => Promise<void>): Promise<void> {
		let next: (() => Promise<void>) | null = first;
		try {
			while (next) {
				const fn = next;
				next = null;
				this.#dirty = false;
				this.#pendingFn = null;
				await fn();
				if (gen !== this.#gen) return;
				if (this.#dirty && this.#pendingFn) {
					next = this.#pendingFn;
				}
			}
		} finally {
			if (gen === this.#gen) {
				this.#running = false;
				this.#inFlight = null;
				this.#dirty = false;
				this.#pendingFn = null;
			}
		}
	}
}
