<!--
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
-->

<script lang="ts">
	import { browser } from '$app/env';
	import { tick } from 'svelte';
	import { fade, fly } from 'svelte/transition';
	import { api, errorText, isTimeout } from '#lib/api.ts';
	import { applyLiveFeed, phaseBoundaryOf, prependOlderPage, SingleFlight } from '#lib/chatWindow.ts';
	import { Latest } from '#lib/refetch.ts';
	import { getRunStore } from '#lib/runContext.svelte.ts';
	import { pageTitle } from '#lib/title.ts';
	import type { ChatBubble, ChatFeed, PhaseCard, ChatUsage, SessionDTO } from '#lib/types.ts';
	import MessageBox from '#lib/components/MessageBox.svelte';
	import SessionStateBadges from '#lib/components/SessionStateBadges.svelte';
	import { ComposerState } from '#lib/composer.svelte.ts';
	import { deliver, type MessageOptions } from '#lib/composerSend.ts';
	import { serverSettings } from '#lib/serverSettings.svelte.ts';
	import { auth } from '#lib/auth.svelte.ts';
	import ChatMessages from '#lib/components/ChatMessages.svelte';
	import StatusBadge from '#lib/components/StatusBadge.svelte';
	import SessionStateIcons from '#lib/components/SessionStateIcons.svelte';
	import { subagentTree } from '#lib/subagentTree.ts';
	import ArtifactBrowser from '#lib/components/ArtifactBrowser.svelte';
	import { goto } from '$app/navigation';
	import { renderMarkdown } from '#lib/markdown.ts';
	import { logHref } from '#lib/logView.svelte.ts';
	import { AndroidLogoIcon, FolderIcon, PathIcon, ScrollIcon } from 'phosphor-svelte';
	import { iconForName } from '#lib/sessionIcon.ts';
	import { atLeast } from '#lib/viewport.svelte.ts';
	import { dismissKeyboardOnScroll } from '#lib/dismissKeyboardOnScroll.ts';
	import { toolIcon } from '#lib/toolIcon.ts';

	const store = getRunStore();
	const chatbotSession = $derived(store.detail?.sessions.find((s) => s.agent_type === 'chatbot'));
	const chatbotSid = $derived(chatbotSession?.session_id ?? '');

	// Status-bar state, derived live from store.detail (refreshed on
	// status_change / step_advanced).
	const working = $derived(chatbotSession?.status === 'ongoing');
	const unhealthy = $derived(chatbotSession?.status === 'crashed');
	const step = $derived(chatbotSession?.current_step ?? 0);
	// The sub-agents worth showing below this chatbot (see subagentTree).
	const liveTree = $derived(subagentTree(store.detail?.sessions ?? [], chatbotSid));

	// Indentation: levels 1-3 cost 12px each, deeper levels 4px, total capped at
	// 64px. A normal two-or-three-level tree is indented exactly; a runaway nine
	// deep still fits a 235px panel instead of being pushed off its right edge.
	// Every level keeps its own offset, so no depth marker or tooltip is needed to
	// recover what a hard clamp would have thrown away.
	function indentAt(level: number): number {
		if (level <= 0) return 0;
		return Math.min(level <= 3 ? 12 * level : 36 + 4 * (level - 3), 64);
	}
	const indentStep = (level: number) => indentAt(level) - indentAt(level - 1);

	const CHAT_PAGE_SIZE = 100;
	// A chat load still unanswered after this long is abandoned. Loads run one at
	// a time (SingleFlight), so a request that never returned would otherwise
	// hold back every later refresh of the chat.
	const CHAT_LOAD_TIMEOUT_MS = 30_000;
	// After a timed-out load, the next try; an idle chatbot sends no update that
	// would trigger one.
	const CHAT_RETRY_MS = 5_000;
	let retryTimer: ReturnType<typeof setTimeout> | undefined;
	function cancelRetry() {
		clearTimeout(retryTimer);
		retryTimer = undefined;
	}
	let messages = $state<ChatBubble[]>([]);
	let phaseCards = $state<PhaseCard[]>([]);
	let usage = $state<ChatUsage | null>(null);
	let hasMore = $state(false);
	let nextBeforeStep = $state<number | null>(null);
	let loadingOlder = $state(false);
	let loadedOlder = false;
	const chatLoad = new SingleFlight();
	const latestOlder = new Latest();
	// The live streaming assistant bubble. `step` is the call step the chunk
	// carries (the assistant's own slot, T) so the preview renders in its
	// chronological position — peers that arrive DURING generation land at T+1 and
	// must stay below it, matching the settled order once the stream finalizes.
	let preview = $state<{ text: string; thoughts: string; step: number } | null>(null);
	let compacting = $state(false); // true while the agent summarizes an overlong context
	// Operator messages shown instantly, before the server round-trip + SSE land.
	let optimistic = $state<{ key: string; content: string; at: number }[]>([]);
	let error = $state('');
	let starting = $state(false);

	let scrollEl = $state<HTMLDivElement>();
	let pinned = true; // follow the bottom unless the operator scrolls up

	// Intra-turn timestamp clustering: a left-aligned timestamp separates clusters

	async function startChatbot() {
		starting = true;
		error = '';
		try {
			await api.startChatbot(store.runId);
			await store.refresh();
		} catch (e) {
			// errorText suppresses the redundant local banner for an unreachable
			// server (the global ServerStatusBanner already covers that case).
			error = errorText(e);
		} finally {
			starting = false;
		}
	}

	// previewFinalized: has the assistant's turn at `step` landed in the feed?
	// Pure, so the rule can be reasoned about (and tested) without a DOM: either
	// the committed message is visible, or it has already been rolled into a
	// closed phase. step 0 means the preview never carried one — treat any
	// chatbot message as the finalize, which is the old behaviour.
	function previewFinalized(step: number, feed: ChatFeed): boolean {
		if (step <= 0) return feed.messages.some((m) => m.kind === 'chatbot');
		return (
			feed.messages.some((m) => m.kind === 'chatbot' && m.step >= step) ||
			feed.phase_cards.some((c) => c.end_step >= step)
		);
	}

	// appendChunk folds a stream_chunk into the live preview. Every chunk of one
	// LLM call carries that call's step, and each call is committed as its own
	// chatbot message, so a step change means a new message has started.
	function appendChunk(
		prev: { text: string; thoughts: string; step: number } | null,
		step: number,
		textDelta: string,
		thoughtsDelta: string
	): { text: string; thoughts: string; step: number } {
		// A chunk for a DIFFERENT step belongs to a different assistant message, so
		// appending would merge two answers into one block — the new turn's thoughts
		// tacked onto the old thinking block, its text run on below. That only
		// happens when the previous preview was never retired (a cancelled turn, or
		// a finalize we missed), and it is worth surviving rather than trusting.
		// step 0 means the event carried none: treat it as the same turn.
		const sameTurn = prev !== null && (step === 0 || prev.step === 0 || prev.step === step);
		const base = sameTurn ? prev : { text: '', thoughts: '', step };
		return {
			text: base.text + textDelta,
			thoughts: base.thoughts + thoughtsDelta,
			step: step || base.step
		};
	}

	function requestLoad(runId: string, sid: string) {
		void chatLoad.trigger((gen) => load(runId, sid, gen));
	}

	async function load(runId: string, sid: string, gen: number) {
		cancelRetry(); // this load is the next try
		try {
			const feed = await api.getChat(runId, sid, {
				limit: CHAT_PAGE_SIZE,
				signal: AbortSignal.timeout(CHAT_LOAD_TIMEOUT_MS)
			});
			// Ignore responses from a prior run/session after reset().
			if (runId !== store.runId || sid !== chatbotSid || !chatLoad.isCurrent(gen)) return;
			// Clear the streaming preview ONLY when the assistant's own message has
			// finalized, so the live text swaps seamlessly into the committed one. A
			// refetch triggered by a PEER message (operator / sub-agent) arriving
			// mid-stream must NOT wipe it: that peer renders above (in `messages`)
			// while the stream keeps accumulating below.
			//
			// Ask whether the preview's OWN step is accounted for, rather than
			// whether the feed grew. The live list is not monotonic: /chat rolls
			// closed phases into cards and drops those steps from `messages`, so a
			// phase closing mid-turn — likeliest during a long generation, which is
			// exactly when it hurts — leaves FEWER messages than before and made a
			// count comparison read "not finalized". The committed message then
			// rendered above a preview that was never retired: the same text twice,
			// until a reload.
			const finalized = previewFinalized(preview?.step ?? 0, feed);
			phaseCards = feed.phase_cards;
			usage = feed.usage;
			const next = applyLiveFeed(
				{ messages, hasMore, nextBeforeStep, loadedOlder },
				feed,
				loadedOlder || loadingOlder
			);
			messages = next.messages;
			hasMore = next.hasMore;
			nextBeforeStep = next.nextBeforeStep;
			loadedOlder = next.loadedOlder;
			// A successful refetch clears any stale transient-error banner (e.g. a
			// brief UberProxy/network blip on a prior poll) — the chat is demonstrably
			// healthy again. Without this the red banner sticks over a working chat.
			error = '';
			if (finalized) {
				preview = null;
			}
			// Drop optimistic bubbles once the canonical message lands (content
			// match) or after 30s (safety, e.g. a send that silently differed).
			const present = new Set(messages.filter((m) => m.kind === 'operator').map((m) => m.content));
			const cutoff = Date.now() - 30_000;
			optimistic = optimistic.filter((o) => !present.has(o.content) && o.at > cutoff);
			await tick(); // let the bubbles render before measuring scrollHeight
			maybeScroll();
		} catch (e) {
			if (runId === store.runId && sid === chatbotSid && chatLoad.isCurrent(gen)) {
				if (isTimeout(e)) {
					error = 'Loading the chat timed out; trying again.';
					cancelRetry();
					retryTimer = setTimeout(() => {
						retryTimer = undefined;
						if (runId === store.runId && sid === chatbotSid && chatLoad.isCurrent(gen)) requestLoad(runId, sid);
					}, CHAT_RETRY_MS);
				} else {
					error = errorText(e); // '' when unreachable (global banner covers it)
				}
			}
		}
	}

	async function loadOlder() {
		const runId = store.runId;
		const sid = chatbotSid;
		const requestedBeforeStep = nextBeforeStep;
		if (!runId || !sid || !hasMore || requestedBeforeStep === null || loadingOlder) return;
		const isCurrent = latestOlder.start(`${runId}:${sid}`);
		loadingOlder = true;
		try {
			const older = await api.getChat(runId, sid, {
				limit: CHAT_PAGE_SIZE,
				beforeStep: requestedBeforeStep,
				signal: AbortSignal.timeout(CHAT_LOAD_TIMEOUT_MS)
			});
			if (runId !== store.runId || sid !== chatbotSid || !isCurrent()) return;
			const sc = scrollEl;
			const prevHeight = sc?.scrollHeight ?? 0;
			const prevTop = sc?.scrollTop ?? 0;
			const prevLen = messages.length;
			const next = prependOlderPage(
				{ messages, hasMore, nextBeforeStep, loadedOlder },
				older,
				phaseBoundaryOf(phaseCards),
				requestedBeforeStep
			);
			messages = next.messages;
			hasMore = next.hasMore;
			nextBeforeStep = next.nextBeforeStep;
			loadedOlder = next.loadedOlder;
			error = '';
			if (sc && messages.length > prevLen) {
				await tick();
				sc.scrollTop = prevTop + (sc.scrollHeight - prevHeight);
			}
		} catch (e) {
			if (runId === store.runId && sid === chatbotSid && isCurrent()) {
				error = isTimeout(e) ? 'Loading older messages timed out.' : errorText(e);
			}
		} finally {
			if (isCurrent()) loadingOlder = false;
		}
	}

	// Scroll to the bottom on new content, but only while pinned (the operator
	// hasn't scrolled up to read history).
	function maybeScroll() {
		if (!pinned || !scrollEl) return;
		const el = scrollEl;
		requestAnimationFrame(() => (el.scrollTop = el.scrollHeight));
	}

	// The message's options. The chatbot never concludes, so it's never offered
	// verification.
	const composerState = new ComposerState(() => !!chatbotSession && !chatbotSession.interactive);

	// Wrap send with an optimistic echo; rollback + rethrow on failure so the
	// MessageBox keeps the draft for retry. A repeat has no echo: the loop's
	// first tick is the message, labelled as a tick.
	async function sendMessage(content: string, opts: MessageOptions) {
		const opt = { key: crypto.randomUUID(), content, at: Date.now() };
		if (!opts.loop) optimistic = [...optimistic, opt];
		pinned = true; // sending jumps back to the bottom
		maybeScroll();
		try {
			const sent = await deliver(api, store.runId, chatbotSid, content, opts, serverSettings.now());
			if (sent.kind === 'loop') void store.refresh(); // its badge, at once
			error = ''; // a successful send clears any stale transient-error banner
		} catch (e) {
			optimistic = optimistic.filter((o) => o.key !== opt.key);
			error = errorText(e); // '' when unreachable (global banner covers it)
			throw e;
		}
	}

	// --- Tool-call detail popup ---
	// The chat feed deliberately omits tool-result bodies (they're large), so on
	// demand we fetch the call's step via the existing /events?step=N endpoint
	// (the step is already known — no DB-wide id search), find the call + its
	// matching tool_result by id, and render the pair in a modal via <ToolCall>.
	// ALWAYS a modal (native <dialog>), regardless of viewport: a tool call is
	// tied to one specific past event, not standing reference content, so it

	// --- Right-hand side panel: AMBIENT content (data-driven, no open/close
	// state of its own) + ARTIFACTS (the one remaining user-toggled, "transient"
	// slot). Ambient content (today: active sub-agents) is shown whenever
	// present, full detail by default. Opening artifacts never REPLACES it —
	// artifacts gets the bulk of the panel and ambient content demotes to a
	// compact footer, so a forgotten-open artifacts browser can never hide live
	// status.
	let artifactsOpen = $state(false);
	// Ref to the mounted ArtifactBrowser, so a pill click can imperatively
	// (re)open a file even when the browser is already showing a different one
	// (its initialFile prop only reacts to a CHANGED value — see openArtifactFile).
	let artifactBrowser = $state<ArtifactBrowser>();
	// Deep-selects a file when artifacts opens from a $AMPLIO_ARTIFACT_DIR/ pill
	// (ArtifactBrowser's `initialFile` prop); '' = open at the root.
	let artifactInitialFile = $state('');
	// The artifact browser reports its currently-previewed file here (bind), so
	// the header's Expand can open the full page at exactly that file.
	let artifactSelectedFile = $state('');
	// Persist the operator's open/closed choice AND currently-selected file per
	// run (not globally — a preference on one run shouldn't leak into another),
	// so both survive a reload. Read once when the run resolves; every change
	// writes back.
	const artifactsOpenKey = $derived(store.runId ? `amplio-artifacts-open:${store.runId}` : '');
	const artifactFileKey = $derived(store.runId ? `amplio-artifacts-file:${store.runId}` : '');
	// Guards the write-back effects below against a startup race: restoring
	// artifactsOpen=true also sets artifactInitialFile, but ArtifactBrowser only
	// mirrors that into artifactSelectedFile (bind:selectedFile) a render cycle
	// later, once it mounts and deep-selects it. Without this gate, the write
	// effect fires the INSTANT artifactFileKey resolves — with the still-stale
	// default '' — and clobbers the just-restored value in localStorage before
	// the child ever reports the real selection back. Closed immediately on every
	// restore (incl. a run switch, so the OLD run's file can't leak into the NEW
	// run's key), reopened one tick later once the mount has settled.
	let artifactsHydrated = $state(false);
	$effect(() => {
		if (!browser || !artifactsOpenKey) return;
		artifactsHydrated = false;
		// Compute the restored value into a LOCAL first, not `artifactsOpen ? ... :
		// ...` directly — branching on the live state would make $effect track
		// `artifactsOpen` as a dependency too (it auto-tracks every reactive read,
		// not just artifactsOpenKey), turning every later toggleArtifacts() click
		// into a re-trigger of THIS restore effect, which immediately overwrites
		// the click with whatever was last persisted. Reading from the local instead
		// keeps this effect's only dependency the run-scoped keys, as intended.
		const restoredOpen = localStorage.getItem(artifactsOpenKey) === '1';
		artifactsOpen = restoredOpen;
		// Only restore the file selection alongside a restored-open state, so it
		// can't linger and resurface on a LATER manual open (mirrors toggleArtifacts,
		// which always clears artifactInitialFile on close).
		artifactInitialFile = restoredOpen ? (localStorage.getItem(artifactFileKey) ?? '') : '';
		tick().then(() => {
			artifactsHydrated = true;
		});
	});
	$effect(() => {
		if (browser && artifactsOpenKey) localStorage.setItem(artifactsOpenKey, artifactsOpen ? '1' : '0');
	});
	$effect(() => {
		if (browser && artifactFileKey && artifactsHydrated) {
			localStorage.setItem(artifactFileKey, artifactSelectedFile);
		}
	});

	// px; below this there's no room for the aside at all. Measured, not guessed:
	// the conversation column has priority, so the panel gets width ~= viewport
	// - 1062, and a worst-case sub-agent row (longest nickname + "awaiting" badge)
	// needs ~240px before its status badge overflows. At the old 1100 the panel was
	// 47px wide -- narrower than a session name -- so the aside appeared long
	// before it could show anything. Below this the sub-agent count still shows in
	// the status bar, which is the honest rendering at that width.
	const SIDE_PANEL_MIN = 1320;
	// A media query, not a bound innerWidth: only the crossing matters, and a
	// drag (or an iOS URL-bar collapse) should not re-evaluate the whole view.
	// Same threshold, same firing point — body is overflow:hidden, so there is
	// no root scrollbar for the two measurements to disagree about.
	// Created at the top level, not inside the $derived: a query built during a
	// reaction never subscribes it (see #lib/viewport.svelte.ts).
	const sidePanelRoom = atLeast(SIDE_PANEL_MIN);
	const panelMode = $derived(sidePanelRoom.current);
	// The aside renders when there's room AND something to show — either ambient
	// content or the artifacts browser. Never shown just because it COULD be.
	const asideVisible = $derived(panelMode && (liveTree.rows || artifactsOpen));

	// --- Draggable split between the conversation column and the aside ---
	// The conversation column is a fixed 54rem by default (see .chat) and the
	// aside takes the remainder. That default is a good READING width, but it is a
	// bad ARTIFACT width: a wide file, a diff or an image wants the room. So the
	// divider between them is draggable, and the operator's choice overrides the
	// default flex-basis for as long as the aside is showing.
	//
	// Stored in px (not a fraction): the conversation column is a reading measure,
	// so it should stay put when the window resizes and let the panel absorb the
	// change — the same contract the non-dragged layout already has. Scoped to the
	// run, like the artifacts prefs above: how much room the panel deserves is a
	// property of what that run put in it (a run whose artifacts are wide diffs
	// wants a different split from one that only ever shows sub-agent rows), and a
	// split dragged for one run shouldn't follow you into the next.
	const splitKey = $derived(store.runId ? `amplio-chat-split:${store.runId}` : '');
	// Floors, in px. Below CHAT_MIN the conversation stops being readable (and its
	// composer/status bar start wrapping); below PANEL_MIN the artifact browser's
	// breadcrumb toolbar can no longer show a path. Dragging past either end just
	// stops, rather than being refused, so a fast flick lands on the extreme.
	const CHAT_MIN = 380;
	const PANEL_MIN = 320;
	// The two 1rem flex gaps plus the divider's own hit area — width the split
	// spends on chrome, which neither side can claim.
	const SPLIT_GUTTER = 42;

	// null = untouched, i.e. use the CSS default (54rem). Kept as null rather than
	// eagerly resolved to px so the default can change in CSS alone, and so a
	// reset (double-click) is a real reset.
	let chatWidth = $state<number | null>(null);
	let layoutWidth = $state(0); // bind:clientWidth of .chat-layout
	let chatEl = $state<HTMLElement>();
	let dragging = $state(false);

	// Clamp against the CURRENT pane width, not the width at drag time: this runs
	// as part of the derived style below, so shrinking the window re-clamps a
	// stored width instead of pushing the panel under its floor (or off-pane).
	function clampChat(px: number): number {
		const max = layoutWidth - PANEL_MIN - SPLIT_GUTTER;
		// Pre-measure (SSR/first frame) or a pane too small to honour both floors:
		// leave the request alone; CSS min-width:0 keeps it from overflowing and the
		// next real measurement clamps it.
		if (!layoutWidth || max < CHAT_MIN) return px;
		return Math.round(Math.min(Math.max(px, CHAT_MIN), max));
	}
	// Only overrides the default while the aside is actually on screen — with no
	// panel to trade width with, the conversation goes back to its centered 54rem
	// reading column instead of sitting at whatever width the last drag left it.
	const chatStyle = $derived(
		asideVisible && chatWidth !== null ? `flex: 0 0 ${clampChat(chatWidth)}px` : ''
	);

	// Restore on every run switch, not just on mount: the chat view is reused
	// across runs, so a run with no stored width has to actively reset to null
	// (the CSS default) rather than inherit the previous run's split.
	$effect(() => {
		if (!browser || !splitKey) return;
		const saved = Number(localStorage.getItem(splitKey));
		chatWidth = Number.isFinite(saved) && saved > 0 ? saved : null;
	});
	// Skipped mid-drag: the value changes every pointer frame and only the one it
	// settles on is worth a synchronous localStorage write. Reading `dragging`
	// makes this effect re-run when the drag ends, which is when it persists.
	//
	// Runs AFTER the restore effect above on a run switch (effects fire in
	// creation order), so it writes the value that was just restored for the new
	// key, never the outgoing run's width into the incoming run's key.
	$effect(() => {
		if (!browser || !splitKey || dragging) return;
		if (chatWidth === null) localStorage.removeItem(splitKey);
		else localStorage.setItem(splitKey, String(chatWidth));
	});

	// Measured live rather than read from `chatWidth`, so the first drag starts
	// from wherever the CSS default put the column (chatWidth is still null then).
	function currentChatWidth(): number {
		return chatEl?.getBoundingClientRect().width ?? 0;
	}

	// Pointer events + pointer capture (not window-level mousemove): capture keeps
	// the stream coming to the divider even when the cursor outruns it or crosses
	// an iframe/textarea, and covers touch/pen with the same code path.
	function startDrag(e: PointerEvent) {
		if (e.button !== 0) return;
		const handle = e.currentTarget as HTMLElement;
		const startX = e.clientX;
		const startW = currentChatWidth();
		dragging = true;
		handle.setPointerCapture(e.pointerId);
		const move = (ev: PointerEvent) => {
			chatWidth = clampChat(startW + (ev.clientX - startX));
		};
		const stop = (ev: PointerEvent) => {
			dragging = false;
			handle.releasePointerCapture?.(ev.pointerId);
			handle.removeEventListener('pointermove', move);
			handle.removeEventListener('pointerup', stop);
			handle.removeEventListener('pointercancel', stop);
		};
		handle.addEventListener('pointermove', move);
		handle.addEventListener('pointerup', stop);
		handle.addEventListener('pointercancel', stop);
		// Stops the drag from selecting the transcript text it passes over.
		e.preventDefault();
	}

	// The divider is a focusable role="separator", so the split is reachable
	// without a pointer. Shift = coarse step, Home/End slam to the floors.
	function onDividerKey(e: KeyboardEvent) {
		const step = e.shiftKey ? 64 : 16;
		const w = currentChatWidth();
		if (e.key === 'ArrowLeft') chatWidth = clampChat(w - step);
		else if (e.key === 'ArrowRight') chatWidth = clampChat(w + step);
		else if (e.key === 'Home') chatWidth = clampChat(0); // clamps to CHAT_MIN
		else if (e.key === 'End') chatWidth = clampChat(Number.MAX_SAFE_INTEGER);
		else if (e.key === 'Enter' || e.key === ' ') chatWidth = null; // reset
		else return;
		e.preventDefault();
	}

	// While dragging, the cursor must stay col-resize and nothing may select,
	// even where the pointer currently is (over the transcript, the browser, an
	// input). Cheapest correct way is a body class for the duration.
	$effect(() => {
		if (!browser || !dragging) return;
		document.body.classList.add('col-resizing');
		return () => document.body.classList.remove('col-resizing');
	});

	// Open an artifact file (from a $AMPLIO_ARTIFACT_DIR/ pill). Only makes sense
	// with panel room; on a narrow viewport we send the operator to the full
	// Artifacts page instead (deep-linked to the file).
	function openArtifactFile(file: string) {
		if (!panelMode) {
			// Empty file = root chip: open the full Artifacts page at the root (no ?file).
			const q = file ? `?file=${encodeURIComponent(file)}` : '';
			goto(`/runs/${store.runId}/artifacts${q}`);
			return;
		}
		if (artifactsOpen && artifactBrowser) {
			// Already open: the initialFile prop won't re-trigger a deep-select when
			// `file` is unchanged (e.g. re-clicking the same pill, or clicking a pill
			// for the file that seeded the panel while the user has since browsed
			// elsewhere). Drive the (re)select imperatively so it always lands. An
			// empty file is the root chip → navigate to the artifact root.
			if (file) {
				artifactBrowser.openFile(file);
			} else {
				artifactBrowser.openRoot();
			}
		} else {
			// Fresh open: seed via the prop; the browser deep-selects on mount (or
			// opens at the root when file is empty).
			artifactInitialFile = file;
			artifactsOpen = true;
		}
	}

	// The shell header's Artifacts toggle: it means exactly one thing (open/close
	// the artifacts browser) regardless of what ambient content is also showing.
	// On narrow viewports there's no aside at all, so this routes to the full
	// Artifacts page instead.
	function toggleArtifacts() {
		if (!panelMode) {
			goto(`/runs/${store.runId}/artifacts`);
			return;
		}
		artifactsOpen = !artifactsOpen;
		if (!artifactsOpen) artifactInitialFile = '';
	}

	// The panel's "Expand" bridge: leave the chat and open the full Artifacts page
	// at the given file (or the browser root).
	function expandArtifact(file: string) {
		const q = file ? `?file=${encodeURIComponent(file)}` : '';
		goto(`/runs/${store.runId}/artifacts${q}`);
	}

	// Event delegation for artifact pills inside {@html} markdown: a click on a
	// [data-artifact-path] element opens that file in the panel. One listener on
	// the scroll container covers every rendered message. Implemented as an ACTION
	// (imperative listener) rather than an inline onclick: the delegation target is
	// the non-interactive scroll div, and an inline handler there trips the a11y
	// lint — the real interactive elements are the <button.artifact-pill> pills
	// (keyboard-activatable), whose clicks bubble here.
	function artifactPills(node: HTMLElement) {
		const handler = (e: MouseEvent) => {
			const el = (e.target as HTMLElement)?.closest?.('[data-artifact-path]');
			if (!el) return;
			e.preventDefault();
			// The attribute is guaranteed present (closest matched on it); an empty
			// value is the ROOT chip (a bare folder mention), which openArtifactFile
			// routes to the artifact root.
			openArtifactFile(el.getAttribute('data-artifact-path') ?? '');
		};
		node.addEventListener('click', handler);
		return { destroy: () => node.removeEventListener('click', handler) };
	}

	function formatTokens(n: number): string {
		return n >= 1000 ? `${(n / 1000).toFixed(n < 10_000 ? 1 : 0)}k` : String(n);
	}

	$effect(() => {
		const runId = store.runId;
		const sid = chatbotSid;
		chatLoad.reset();
		latestOlder.reset();
		messages = [];
		phaseCards = [];
		hasMore = false;
		nextBeforeStep = null;
		loadingOlder = false;
		loadedOlder = false;
		preview = null;
		compacting = false;
		error = '';
		pinned = true;
		composerState.reset();
		if (!runId || !sid) return;
		requestLoad(runId, sid);
		const off = store.on((ev) => {
			// refetch_all is the (re)connection prime (global, no session_id). Use
			// it to recover after a dropped SSE / server restart — an idle chatbot
			// emits no session_bump, so this is the only reload signal then.
			if (ev.kind === 'refetch_all') {
				requestLoad(runId, sid);
				return;
			}
			if (ev.session_id !== sid) return;
			if (ev.kind === 'session_bump') {
				requestLoad(runId, sid); // load() clears the preview once the real message is in
			} else if (ev.kind === 'stream_chunk') {
				preview = appendChunk(preview, ev.step ?? 0, ev.text_delta ?? '', ev.thoughts_delta ?? '');
				maybeScroll();
			} else if (ev.kind === 'ephemeral_agents' && ev.ephemeral_kind === 'compaction') {
				// Context compaction for THIS session (session_id == sid, gated above)
				// started/ended — toggle the "compacting…" indicator directly off the
				// event (no refetch).
				compacting = ev.active === true;
				maybeScroll();
			}
		});
		return () => {
			off();
			cancelRetry();
			chatLoad.reset();
			latestOlder.reset();
		};
	});

	// Scrollport height as the ResizeObserver last saw it. Measured against it, a
	// scroll event that lands after a resize but before the observer (a re-pin
	// queued just before the keyboard opened) still reads as "at the bottom".
	let seenH = 0;
	function onScroll() {
		if (!scrollEl) return;
		const h = seenH || scrollEl.clientHeight;
		pinned = scrollEl.scrollHeight - scrollEl.scrollTop - h < 80;
	}

	// A shrinking scrollport (keyboard opening, composer growing) fires no scroll
	// event; re-pin so the latest message stays above the composer.
	$effect(() => {
		const el = scrollEl;
		if (!el) return;
		const ro = new ResizeObserver(() => {
			seenH = el.clientHeight;
			maybeScroll();
		});
		ro.observe(el);
		// An A2UI form grows after layout (its renderer loads late): stay pinned.
		el.addEventListener('a2form-resize', maybeScroll);
		return () => {
			ro.disconnect();
			el.removeEventListener('a2form-resize', maybeScroll);
		};
	});

	// (Chat-tab title "●" indicator removed — superseded by the run-level
	// unread system: a settled-state transition while the tab is hidden flips
	// the favicon dot AND surfaces a row badge on the dashboard.
	// See src/lib/updates.svelte.ts.)

	// Type-to-activate: a visible character typed anywhere on the page (no
	// modifier, focus not already in a field) jumps to the composer so you can
	// just start typing. We don't preventDefault, so the character itself lands in
	// the now-focused textarea.
	let composer = $state<HTMLTextAreaElement>();
	$effect(() => {
		if (!browser || !chatbotSid) return;
		const onKey = (e: KeyboardEvent) => {
			if (e.defaultPrevented || e.ctrlKey || e.metaKey || e.altKey || e.isComposing) return;
			if (e.key.length !== 1 || e.key === ' ') return; // visible char only
			const el = document.activeElement as HTMLElement | null;
			if (el && (/^(INPUT|TEXTAREA|SELECT)$/.test(el.tagName) || el.isContentEditable)) {
				return; // already typing somewhere (a select types ahead)
			}
			// An option's form is open: a key there is the form's, even with the
			// focus on <body> after a press on its label or padding.
			if (composerState.open || el?.closest('[role="dialog"], dialog')) return;
			// Same for an A2UI form in the transcript (its chips take digits).
			if (el?.closest('.a2form')) return;
			composer?.focus();
		};
		window.addEventListener('keydown', onKey);
		return () => window.removeEventListener('keydown', onKey);
	});

	// Tab title: "chat · <run> · Amplio". Most-specific bit (page kind) goes
	// first so it survives OS truncation; the run identifier carries enough
	// context to distinguish multiple open chats.
	const runLabel = $derived(store.detail?.title || store.detail?.task || store.runId);
</script>

<svelte:head>
	<title>{pageTitle(runLabel)}</title>
</svelte:head>

{#if !store.detail}
	<p class="dim">Loading…</p>
{:else if !chatbotSid}
	<!-- Empty-state for autonomous runs with no chatbot session yet. Plain
	     left-aligned text + a single button — no card chrome, so the page
	     doesn't render a half-width box on wide viewports. Workspace
	     sharing / read-only semantics are NOT mentioned: those are
	     constraints the chatbot itself handles; the operator doesn't need
	     to know them up front. "Co-pilot" avoided to dodge the Microsoft
	     branding collision. -->
	<div class="startcard">
		<p>
			Autonomous run — start a companion chatbot to inspect results or steer ongoing run.
		</p>
		{#if auth.authed}
			<button class="primary" onclick={startChatbot} disabled={starting}>
				{starting ? 'Starting…' : 'Start Chat'}
			</button>
		{:else}
			<p class="dim small">Read-only view — the run owner can start a chat.</p>
		{/if}
		{#if error}<p class="err">{error}</p>{/if}
	</div>
{:else}
	<div class="chat-layout" bind:clientWidth={layoutWidth}>
		<!-- Artifacts toggle: rendered floating over chat when the aside isn't shown
		     (nothing ambient, artifacts closed), or inside the aside's header once it
		     is. Always means the same thing — open/close the artifacts browser. -->
		{#snippet artifactsToggle(float: boolean)}
			<button
				class="panel-toggle"
				class:panel-toggle--float={float}
				class:on={artifactsOpen}
				title={artifactsOpen ? 'Close artifacts' : 'Open artifacts'}
				aria-pressed={artifactsOpen}
				onclick={toggleArtifacts}
			>
				<FolderIcon size={16} weight="bold" />
				<span>Artifacts</span>
			</button>
		{/snippet}
		<!-- 0-arg wrapper so the toggle can be passed as ArtifactBrowser's
		     `toolbarEnd` Snippet prop, riding at the end of ITS toolbar row when
		     artifacts is open (so the button stays in the same header spot whether
		     that row is showing "Status" or the browser's own breadcrumbs). -->
		{#snippet artifactsHeaderToggle()}
			{@render artifactsToggle(false)}
		{/snippet}
		{#if panelMode && !asideVisible}
			<div transition:fade={{ duration: 150 }}>
				{@render artifactsToggle(true)}
			</div>
		{/if}
		<!-- Sub-agent status, as snippets sharing one data source so the aside and
		     its compact footer / the status bar never duplicate the rendering logic:
		       - subagentsRows: one line per sub-agent (icon, name, task fade, status
		         badge, step, then its verification and loop icons) — used in the
		         aside where there's room, one row per line.
		       - subagentsCompact: a one-line count — used in the status bar
		         (always: whether the aside is showing the full rows elsewhere, or
		         there's no room for an aside at all) and in the aside's own footer
		         once artifacts is open. -->
		{#snippet subagentsRows()}
			{@render subagentBranch(chatbotSid, 1)}
		{/snippet}
		<!-- Recursive: a branch renders its rows, then nests each row's own branch in
		     a wrapper carrying that level's indent and guide line. Nesting (rather
		     than a flat list with a computed padding) is what draws one rail per
		     ancestor, which is what makes the 4px steps of a deep tree legible. -->
		{#snippet subagentBranch(parentId: string, level: number)}
			{#each liveTree.kept.get(parentId) ?? [] as s (s.session_id)}
				{@const SubIcon = iconForName(s.session_id) ?? AndroidLogoIcon}
				<!-- The row is a link, so its verification and loop icons (links to the
				     Inspector) sit beside it rather than inside, as in SessionTree. -->
				<div class="sa-line">
					<a
						class="sa-row"
						href={`/runs/${store.runId}/sessions/${s.session_id}`}
						title={level > 1 ? `spawned by ${parentId}` : undefined}
					>
						<SubIcon size={14} />
						<span class="sa-name mono">{s.session_id}</span>
						{#if s.task}<span class="sa-task dim small" title={s.task}>{s.task}</span>{/if}
						<StatusBadge status={s.status} />
						<!-- Step count: the icon form costs ~3 characters, which the row can
						     afford where the word "step" could not. How far along a sub-agent
						     is, is the second question after whether it is still running. -->
						<span class="sa-step dim small" title="step {s.current_step}">
							<PathIcon size={12} weight="bold" />{s.current_step}
						</span>
					</a>
					<SessionStateIcons runId={store.runId} session={s} />
				</div>
				{#if liveTree.kept.has(s.session_id)}
					<div class="sa-kids" style="margin-left: {indentStep(level)}px">
						{@render subagentBranch(s.session_id, level + 1)}
					</div>
				{/if}
			{/each}
		{/snippet}
		<!-- `clickable`: only the aside's OWN footer (rendered while artifacts is
		     already open) makes this act like "expand" — clicking toggles artifacts
		     closed, revealing the full subagentsRows underneath. The status-bar use
		     has no such row to reveal (there's no aside at all, or artifacts isn't
		     open there), so it stays plain, unclickable text. -->
		{#snippet subagentsCompact(clickable: boolean = false)}
			{#if clickable}
				<button class="sa-compact-btn dim small" onclick={toggleArtifacts}>
					<span class="dot working live-indicator"></span>
					<span>{liveTree.live} sub-agent{liveTree.live === 1 ? '' : 's'} active</span>
				</button>
			{:else}
				<span class="sa-compact dim small">
					<span class="dot working live-indicator"></span>
					<span>{liveTree.live} sub-agent{liveTree.live === 1 ? '' : 's'} active</span>
				</span>
			{/if}
		{/snippet}
	<div class="chat" bind:this={chatEl} style={chatStyle}>
		{#if error}<p class="err">{error}</p>{/if}
		<!-- use:artifactPills delegates artifact-pill (data-artifact-path) clicks from
		     the {@html} markdown to open the file in the side panel. -->
		<div
			class="scroll"
			bind:this={scrollEl}
			onscroll={onScroll}
			use:artifactPills
			use:dismissKeyboardOnScroll
		>
			{#each phaseCards as c (c.end_step)}
				<div class="phase">
					<!-- The WHOLE card opens this rolled-up phase in the read-only chat
					     log, but the anchor wraps only the head: the summary below is
					     rendered markdown that may contain its own anchors, and nesting
					     those inside an <a> is invalid HTML. The head's ::after overlay
					     (see .phase-head::after) stretches the hit area over the card
					     instead — one real link, card-sized target, markdown links inside
					     the summary still reachable (they sit above the overlay). -->
					<a
						class="phase-head"
						href={logHref(store.runId, chatbotSid, 'chat', `${c.start_step}-${c.end_step}`)}
						title="Read this phase in the chat log"
					>
						<span class="phase-range mono dim">steps {c.start_step}–{c.end_step}</span>
						<span class="phase-title">{c.title}</span>
						<!-- Explicit affordance: the head looked like plain text, so the
						     link went unnoticed. The icon is the nav rail's Chat-log icon,
						     naming the destination rather than just "this is clickable". -->
						<span class="phase-open dim small"><ScrollIcon size={13} />read</span>
					</a>
					<div class="md dim small">{@html renderMarkdown(c.summary)}</div>
				</div>
			{/each}

			{#if hasMore}
				<div class="load-older-wrap">
					<button
						type="button"
						class="load-older"
						disabled={loadingOlder}
						onclick={loadOlder}
					>
						{loadingOlder ? 'Loading older messages…' : 'Load older messages'}
					</button>
				</div>
			{/if}

			<!-- The transcript itself (bubbles + tool pills + the tool-detail modal)
			     lives in <ChatMessages>, shared verbatim with the read-only session-log
			     viewer. This page keeps only what is live: the scroll container and its
			     pinning, the streaming preview and the optimistic echoes it passes in. -->
			<ChatMessages
				runId={store.runId}
				sid={chatbotSid}
				{messages}
				{scrollEl}
				{preview}
				{optimistic}
				{working}
				onReply={(content) => sendMessage(content, { verify: null, loop: null })}
			/>

			{#if messages.length === 0 && optimistic.length === 0 && !preview && !compacting && phaseCards.length === 0 && !hasMore}
				<p class="dim">No messages yet.</p>
			{/if}
		</div>


		<!-- The status bar always shows just a count, never full per-agent detail:
		     on wide viewports the aside already shows the full rows (no need to
		     duplicate them here); on narrow viewports there's no aside at all, so
		     full detail would wrap the bar across multiple lines past a few
		     sub-agents — a rare enough case that a bare count is an acceptable
		     trade for staying on one line. -->
		<div class="statusbar">
			<div class="sb-lhs">
				{#if compacting}
					<span class="dot working live-indicator"></span>
					<span class="dim small">compacting context…</span>
				{:else if working || liveTree.live > 0}
					<span class="dot working live-indicator"></span>
					<span class="dim small">working</span>
					<!-- Only when the aside ISN'T showing sub-agent info (i.e. narrow
					     viewports: on wide ones asideVisible is true whenever sub-agents are
					     active, and the aside shows them as full rows or a compact footer).
					     Prevents showing the count here AND in the aside simultaneously. -->
					{#if liveTree.live > 0 && !asideVisible}
						{@render subagentsCompact()}
					{/if}
				{:else if unhealthy}
					<span class="dot warn"></span>
					<span class="dim small">last turn crashed — sending will retry</span>
				{:else}
					<span class="dot ok"></span>
					<span class="dim small">chatbot online</span>
				{/if}
				<!-- Its loops (the chatbot never concludes, so it has no verification). -->
				{#if chatbotSession}<SessionStateBadges runId={store.runId} session={chatbotSession} />{/if}
			</div>
			<div class="sb-rhs dim small">
				<span>step {step}</span>
				{#if usage}
					<span class="sep">·</span>
					<span
						title={`prompt ${usage.prompt_tokens} · completion ${usage.completion_tokens} · total ${usage.total_tokens}`}
						>~{formatTokens(usage.total_tokens)} tokens</span
					>
				{/if}
				<span class="sep">·</span>
				<a href={`/runs/${store.runId}/sessions/${chatbotSid}`}>full stream &rarr;</a>
			</div>
		</div>

		{#if auth.authed}
			<MessageBox
				bind:element={composer}
				onSend={sendMessage}
				composer={composerState}
				draftKey={`amplio-chat-draft:${store.runId}:${chatbotSid}`}
				placeholder="Message the chatbot"
			/>
		{/if}
	</div>

	<!-- Right-hand aside: visible whenever there's ambient content (active
	     sub-agents) or the artifacts browser is open. Ambient content is never
	     replaced by opening artifacts — it demotes to a compact footer instead,
	     so an open artifacts browser can't hide live status updates. -->
	<!-- ...and the drag handle that sizes it against the conversation column.
	     role="separator" + tabindex makes it a real, focusable window splitter:
	     arrows nudge, Home/End slam to the floors, Enter/Space (or a double-click)
	     restore the default reading width. Visually a 1px rule (::after) over a
	     much wider invisible grab area. -->
	{#if asideVisible}
		<!-- A focusable separator IS a widget per ARIA (a window splitter), which is
		     exactly what these two rules don't model — they only know "div". -->
		<!-- svelte-ignore a11y_no_noninteractive_tabindex -->
		<!-- svelte-ignore a11y_no_noninteractive_element_interactions -->
		<div
			class="splitter"
			class:dragging
			role="separator"
			aria-orientation="vertical"
			aria-label="Resize the artifacts panel"
			aria-valuenow={chatWidth !== null ? clampChat(chatWidth) : undefined}
			aria-valuemin={CHAT_MIN}
			aria-valuemax={Math.max(CHAT_MIN, layoutWidth - PANEL_MIN - SPLIT_GUTTER)}
			tabindex="0"
			title="Drag to resize · double-click to reset"
			onpointerdown={startDrag}
			ondblclick={() => (chatWidth = null)}
			onkeydown={onDividerKey}
		></div>
		<aside class="side-panel" transition:fly={{ x: 16, duration: 150 }}>
			<!-- Shell header: fixed position always at the top of the aside, but its
			     CONTENT swaps — "Status" + the toggle when showing ambient content, or
			     ArtifactBrowser's own breadcrumb toolbar (with the toggle riding in via
			     toolbarEnd) once artifacts is open. This keeps the toggle button in the
			     same visual spot in both states, and avoids a duplicate "Artifacts"
			     title stacked above the browser's own breadcrumbs. -->
			{#if !artifactsOpen}
				<header class="sp-head">
					<span class="sp-title">Status</span>
					{@render artifactsToggle(false)}
				</header>
				<div class="sp-body">
					{#if liveTree.rows}
						<div class="sp-ambient-head dim small">
							Sub-agents ({[
								liveTree.live ? `${liveTree.live}` : '',
								liveTree.looping ? `${liveTree.looping} looping` : '',
								liveTree.depth > 1 ? `${liveTree.depth} levels` : ''
							]
								.filter(Boolean)
								.join(' \u00b7 ')})
						</div>
						<div class="sp-ambient-list">
						{@render subagentsRows()}
						</div>
					{/if}
				</div>
			{:else}
				<div class="sp-body sp-body--flush sp-body--grow">
					<ArtifactBrowser
						bind:this={artifactBrowser}
						runId={store.runId}
						initialFile={artifactInitialFile}
						bind:selectedFile={artifactSelectedFile}
						compact
						onExpand={expandArtifact}
						expandBase={`/runs/${store.runId}/artifacts`}
						toolbarEnd={artifactsHeaderToggle}
					/>
				</div>
				{#if liveTree.live > 0}
					<footer class="sp-footer">
						{@render subagentsCompact(true)}
					</footer>
				{/if}
			{/if}
		</aside>
	{/if}
	</div>
{/if}

<style>
	/* No card chrome (no border / background / padding) — the empty-state
	   message should read as inline page text, not a boxed panel. Modest
	   max-width keeps the line length comfortable on wide viewports
	   without imposing a visible boundary. */
	.startcard {
		display: flex;
		flex-direction: column;
		align-items: flex-start;
		gap: 0.6rem;
		max-width: 40rem;
	}
	.startcard p {
		margin: 0;
	}
	/* Layout row: the conversation column + an optional right aside. Fills the
	   run layout's scroll pane; each child scrolls internally. Centered as a group
	   so, with no aside, .chat sits centered exactly as before; with an aside, the
	   pair is centered and the aside takes the freed right-hand width. */
	.chat-layout {
		flex: 1;
		min-height: 0;
		display: flex;
		gap: 1rem;
		justify-content: center;
		/* Anchor for the top-right floating Artifacts toggle. */
		position: relative;
	}
	/* Artifacts toggle. Base form is an in-flow labeled pill (used inside the
	   aside's shell header). The --float modifier lifts it to the top-right of the
	   shell interior as the OPEN affordance when the aside isn't rendered at all.
	   Dim by default, accent when selected (artifacts open). */
	.panel-toggle {
		display: inline-flex;
		align-items: center;
		gap: 0.3rem;
		padding: 0.25rem 0.6rem;
		flex-shrink: 0;
		border: 1px solid transparent;
		border-radius: var(--radius-pill);
		background: none;
		color: var(--text-dim);
		font-size: var(--fs-sm);
		cursor: pointer;
	}
	/* Floating variant (aside not rendered): pinned to the top-right of the shell
	   interior. */
	.panel-toggle--float {
		position: absolute;
		top: calc(0.4rem + 1px);
		right: calc(0.5rem + 1px);
		z-index: 5;
		border-color: var(--border);
		background: var(--bg-elev);
	}
	.panel-toggle:hover {
		color: var(--text);
		background: var(--bg-elev2);
	}
	.panel-toggle.on {
		color: var(--accent);
		background: color-mix(in srgb, var(--accent) 14%, transparent);
		border-color: color-mix(in srgb, var(--accent) 40%, transparent);
	}
	/* Fill the run layout's scroll pane; the message list scrolls internally and
	   the status bar + input stay pinned below it. */
	.chat {
		display: flex;
		flex-direction: column;
		gap: 0.6rem;
		min-height: 0;
		/* FIXED reading width: the conversation column is a stable 54rem — centered
		   when solo (via the row's justify-content), and it does NOT reflow when the
		   side panel opens (the panel takes the remaining width, below). max-width
		   caps it to the pane if the pane is ever narrower than 54rem (safety). */
		flex: 0 0 54rem;
		max-width: 100%;
		min-width: 0;
	}
	/* Drag handle between the conversation and the aside. Zero-ish visual weight
	   (a 1px rule drawn by ::after, dim until hovered) over a ~6px + 1rem-of-gap
	   grab area, so it reads as a boundary rather than a control until you reach
	   for it. Not rendered at all without the aside. */
	.splitter {
		flex: 0 0 6px;
		align-self: stretch;
		position: relative;
		cursor: col-resize;
		border-radius: var(--radius-pill);
		/* The gaps on either side belong to the handle for pointer purposes: a
		   6px target is a miss at speed. Negative margins claim them back without
		   changing the visual spacing. */
		margin: 0 -0.35rem;
		touch-action: none; /* pointer capture owns the gesture, not scrolling */
	}
	.splitter::after {
		content: '';
		position: absolute;
		top: 0;
		bottom: 0;
		left: 50%;
		width: 1px;
		transform: translateX(-50%);
		background: var(--border);
		transition: background 120ms ease, width 120ms ease;
	}
	.splitter:hover::after,
	.splitter:focus-visible::after,
	.splitter.dragging::after {
		width: 3px;
		background: var(--accent);
	}
	.splitter:focus-visible {
		outline: none; /* the thickened accent rule IS the focus indicator */
	}
	/* Set on <body> for the duration of a drag: keeps the resize cursor and kills
	   text selection everywhere the pointer travels, not just over the handle. */
	:global(body.col-resizing) {
		cursor: col-resize;
		user-select: none;
	}
	/* The aside takes ALL remaining width. It can't grow unbounded: the whole app
	   is capped at 1600px (root <main>), so this only ever fills the bounded pane
	   remainder. On narrow viewports the aside isn't rendered at all (asideVisible
	   is gated at SIDE_PANEL_MIN in the script) — the tool detail is always a
	   modal regardless, and artifact clicks route to the full Artifacts page. */
	.side-panel {
		flex: 1 1 0;
		min-width: 0;
		display: flex;
		flex-direction: column;
		min-height: 0;
		border: 1px solid var(--border);
		border-radius: var(--radius-md);
		background: var(--bg-elev);
	}
	/* Shell header: fixed chrome, always present whenever the aside is. Title
	   names what's below it ("Status" for ambient content, "Artifacts" once the
	   browser is open). */
	.sp-head {
		display: flex;
		align-items: center;
		justify-content: space-between;
		padding: 0.4rem 0.5rem 0.4rem 0.7rem;
		border-bottom: 1px solid var(--border);
	}
	.sp-title {
		color: var(--text-dim);
		font-size: var(--fs-sm);
		text-transform: uppercase;
		letter-spacing: 0.04em;
	}
	.sp-body {
		flex: 1;
		min-height: 0;
		overflow-y: auto;
		padding: 0.7rem;
	}
	/* Ambient (Status) widgets: a small dim label above each widget's rows. */
	.sp-ambient-head {
		text-transform: uppercase;
		letter-spacing: 0.04em;
		margin-bottom: 0.35rem;
	}
	.sp-ambient-list {
		display: flex;
		flex-direction: column;
		gap: 0.3rem;
	}
	/* One sub-agent row in the aside: one line (icon · name · task fade · status
	   badge), mirroring SessionTree's row layout so a session reads identically
	   in both places. Task truncates via mask-fade (not clipped text), so
	   hovering the row still surfaces the full string via title=. */
	/* The row and, at its end, the session's state icons. */
	.sa-line {
		display: flex;
		align-items: center;
		gap: 0.1rem;
	}
	.sa-row {
		flex: 1 1 auto;
		min-width: 0;
		/* A container so the step can drop out when the panel is narrow. The panel
		   is flex: 1 1 0 — its width is whatever is left over, not a breakpoint — so
		   a viewport media query would only be a guess at this row's width. */
		container-type: inline-size;
		display: flex;
		align-items: center;
		gap: 0.4rem;
		padding: 0.3rem 0.5rem;
		border-radius: var(--radius-sm);
		color: var(--text);
	}
	.sa-row:hover {
		text-decoration: none;
		background: var(--bg-elev2);
	}
	.sa-row > :global(svg) {
		flex-shrink: 0;
		color: var(--text-dim);
	}
	.sa-name {
		/* Shrinks only as a LAST resort: the task fade is flex: 1 1 0 so it gives up
		   its width first, and the badge is fixed. Without this the worst case
		   (deep indent + longest nickname + narrow panel) has no give left and the
		   row overflows its own right edge. */
		flex-shrink: 1;
		min-width: 3rem;
		overflow: hidden;
		text-overflow: ellipsis;
		white-space: nowrap;
		font-size: var(--fs-sm);
		font-weight: 500;
	}
	/* One rail per ancestor. The indent lives on the wrapper rather than as
	   padding on the row so the rail is drawn once per level and the row keeps its
	   full hover/click area. */
	.sa-kids {
		border-left: 1px solid var(--border);
	}
	/* Icon + number as one unit: a tighter gap than the row's own 0.4rem, so it
	   reads as a single item rather than two. */
	.sa-step {
		flex-shrink: 0;
		display: inline-flex;
		align-items: center;
		gap: 0.2rem;
		font-family: var(--mono);
	}
	/* Below this the step drops out: whether a sub-agent is still running beats
	   how far along it is, and the row was already at capacity before the step
	   existed. The number is the worst case measured, not the typical one — the
	   longest nickname (breezy-dolphin, ~95px) + an "awaiting" badge + a 5-digit
	   step + the icon and gaps needs ~276px before the task fade gets any width. */
	@container (max-width: 290px) {
		.sa-step {
			display: none;
		}
	}
	.sa-task {
		flex: 1 1 0;
		min-width: 0;
		overflow: hidden;
		white-space: nowrap;
		mask-image: linear-gradient(to right, black calc(100% - 1.5rem), transparent);
		-webkit-mask-image: linear-gradient(to right, black calc(100% - 1.5rem), transparent);
	}
	/* The artifact browser manages its own scroll/padding, so its host body is
	   flush (no double padding / nested scrollbars). --grow additionally forces it
	   to fill all space ABOVE the ambient footer (rather than sizing to content),
	   so the footer stays pinned to the bottom of the aside. */
	.sp-body--flush {
		overflow: hidden;
		padding: 0;
		display: flex;
		flex-direction: column;
	}
	.sp-body--grow {
		flex: 1 1 auto;
	}
	/* Ambient footer: shown UNDER the artifact browser (never covering it), so
	   an open browser can't hide live status. Fixed height (compact rows only)
	   and visually distinct from the browser content above it. */
	.sp-footer {
		flex: 0 0 auto;
		display: flex;
		flex-direction: column;
		gap: 0.3rem;
		padding: 0.4rem 0.7rem;
		border-top: 1px solid var(--border);
		background: var(--bg);
	}
	/* The aside-footer's compact sub-agent count acts like an "expand" affordance
	   (click closes artifacts, revealing the full subagentsRows underneath) —
	   styled to still read as plain dim text, not an obvious button, since its
	   main job is informational and the click is a bonus shortcut. */
	.sa-compact-btn {
		background: none;
		border: none;
		padding: 0;
		font: inherit;
		color: inherit;
		text-align: left;
		cursor: pointer;
	}
	/* Both compact variants (clickable button + plain span) align a small icon
	   with the label on one baseline. */
	.sa-compact,
	.sa-compact-btn {
		display: inline-flex;
		align-items: center;
		gap: 0.3rem;
	}
	.sa-compact > :global(svg),
	.sa-compact-btn > :global(svg) {
		flex-shrink: 0;
	}
	.sa-compact-btn:hover {
		color: var(--text);
	}
	.scroll {
		flex: 1;
		min-height: 0;
		overflow-y: auto;
		/* No scrollbar: the segment navigator in the right gutter replaces it.
		   Scrolling itself is untouched (wheel, trackpad, keyboard, drag). */
		scrollbar-width: none;
		display: flex;
		flex-direction: column;
		gap: 0.5rem;
		/* Horizontal gutter inside .scroll, so the hover-revealed copy buttons
		   that sit outside each message (left of chatbot, right of bubble) land
		   in this padding area — visible, not clipped. (overflow-y:auto implies
		   overflow-x:auto per CSS spec, so the copy MUST be inside .scroll's box
		   to render. Padding does exactly that.) */
		padding-inline: 1.8rem;
	}
	.statusbar {
		display: flex;
		align-items: center;
		justify-content: space-between;
		gap: 1rem;
		padding: 0.25rem 0.1rem;
		border-top: 1px solid var(--border);
	}
	.sb-lhs {
		display: flex;
		align-items: center;
		gap: 0.45rem;
		flex-wrap: wrap;
		min-width: 0;
	}
	.sb-rhs {
		display: flex;
		align-items: center;
		gap: 0.4rem;
		white-space: nowrap;
	}
	.sb-rhs .sep {
		color: var(--text-dim);
	}
	.dot {
		width: 8px;
		height: 8px;
		border-radius: 50%;
		flex-shrink: 0;
	}
	.dot.ok {
		background: var(--ok);
	}
	.dot.warn {
		background: var(--warn);
	}
	.dot.working {
		background: var(--chat);
		animation: pulse 1.1s ease-in-out infinite;
	}
	@keyframes pulse {
		50% {
			opacity: 0.3;
		}
	}
	.phase {
		position: relative; /* containing block for the head's stretched hit area */
		border: 1px dashed var(--border);
		border-radius: var(--radius-md);
		padding: 0.5rem 0.75rem;
		background: var(--bg);
		cursor: pointer;
	}
	/* Hover is driven by the CARD, not the head: the whole thing is the target,
	   so the whole thing must react (the head-only hover cue was why the link
	   went unnoticed). */
	.phase:hover {
		border-color: var(--accent-dim);
		background: var(--bg-elev);
	}
	.phase:hover .phase-title,
	.phase:hover .phase-open {
		color: var(--accent);
	}
	/* Keyboard parity: the ring lands on the card, not just the head text. */
	.phase:has(.phase-head:focus-visible) {
		outline: 2px solid var(--accent-dim);
		outline-offset: 2px;
	}
	.phase-head {
		display: flex;
		gap: 0.6rem;
		align-items: baseline;
		margin-bottom: 0.2rem;
		color: var(--text);
	}
	.phase-head:hover {
		text-decoration: none;
	}
	/* Stretched link: an invisible overlay that grows the head anchor's hit area
	   to the full card without nesting anchors. */
	.phase-head::after {
		content: '';
		position: absolute;
		inset: 0;
		border-radius: inherit;
	}
	/* … with links inside the summary lifted above it so they stay clickable. */
	.phase .md :global(a) {
		position: relative;
		z-index: 1;
	}
	.phase-title {
		font-weight: 600;
	}
	/* Right-aligned "read" affordance; visible but quiet until hover. */
	.phase-open {
		margin-left: auto;
		flex-shrink: 0;
		display: inline-flex;
		align-items: center;
		gap: 0.25rem;
		align-self: center;
	}
	.load-older-wrap {
		display: flex;
		justify-content: center;
		padding: 0.25rem 0 0.4rem;
	}
	.load-older {
		font-size: var(--fs-sm);
		padding: 0.3rem 0.85rem;
		border-radius: var(--radius-pill);
		border: 1px solid var(--border);
		background: var(--bg-elev);
		color: var(--text-dim);
		cursor: pointer;
	}
	.load-older:hover:not(:disabled) {
		color: var(--text);
		border-color: var(--accent-dim);
	}
	.load-older:disabled {
		opacity: 0.6;
		cursor: default;
	}
	.scroll::-webkit-scrollbar {
		display: none;
	}

	@media (max-width: 640px) {
		/* The page gutter is the left edge. On the right, the scroller runs on to
		   the glass so the segment navigator can overlay its edge, and pads the
		   transcript back to the gutter; the column does the same for the bar and
		   composer. */
		.chat-layout {
			margin-right: calc(-1 * var(--gutter));
		}
		.chat {
			padding-right: var(--gutter);
		}
		.scroll {
			padding-left: 0;
			padding-right: var(--gutter);
			margin-right: calc(-1 * var(--gutter));
			gap: var(--sp-2);
		}
		/* One line at 360: the status text ellipsises before anything wraps. */
		.statusbar {
			min-height: var(--tap);
			padding-block: 0;
			padding-inline: 0;
			gap: var(--sp-3);
		}
		.sb-lhs {
			flex-wrap: nowrap;
			overflow: hidden;
		}
		/* The session's state wins the room: step and tokens are on the full
		   stream, which stays. */
		.sb-rhs > :not(a) {
			display: none;
		}
		.sb-lhs > span:last-of-type,
		.sa-compact > span:last-child {
			min-width: 0;
			overflow: hidden;
			text-overflow: ellipsis;
			white-space: nowrap;
		}
		.sb-rhs a {
			position: relative;
		}
		.sb-rhs a::after {
			content: '';
			position: absolute;
			inset: calc((100% - var(--tap)) / 2) 0;
		}
	}
</style>
