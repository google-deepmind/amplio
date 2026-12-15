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
	import { onMount, tick } from 'svelte';
	import { api } from '#lib/api.ts';
	import { auth } from '#lib/auth.svelte.ts';
	import { goto } from '$app/navigation';
	import { peekRunPrefill, takeRunPrefill } from '#lib/runPrefill.svelte.ts';
	import { viewport } from '#lib/viewport.svelte.ts';
	import { closeOnBack } from '#lib/pickerSheet.svelte.ts';
	import { insertTranscript } from '#lib/voiceText.ts';
	import ModelSelect from './ModelSelect.svelte';
	import BriefingSelect from './BriefingSelect.svelte';
	import WorkspaceField from './WorkspaceField.svelte';
	import ComposerOptions from './ComposerOptions.svelte';
	import VoiceButton from './VoiceButton.svelte';
	import { ComposerState } from '#lib/composer.svelte.ts';
	import { addRootLoop } from '#lib/composerSend.ts';
	import { verifyRequest, type VerifyFields } from '#lib/composerOptions.ts';
	import { serverSettings } from '#lib/serverSettings.svelte.ts';
	import type { LoopFields } from '#lib/loopSchedule.ts';
	import {
		CommandIcon,
		KeyReturnIcon,
		CpuIcon,
		ChatCircleTextIcon,
		CircleNotchIcon,
		MicrophoneIcon
	} from 'phosphor-svelte';

	let mode = $state<'autonomous' | 'interactive'>('autonomous');
	let text = $state(''); // task (autonomous) or opening message (interactive)
	let title = $state('');
	let llm = $state('');
	let workspace = $state('.');
	let briefings = $state<string[]>([]);
	// Verification and a loop on the root agent. The loop repeats its own prompt
	// (default: the task) from one interval after the start; the verification
	// is the task's conclusion, and the loop form's "Verify each tick" is its
	// own (options.loopVerify).
	const options = new ComposerState(() => mode === 'autonomous', { ownLoopVerify: true });
	// A run that started but whose loop couldn't be set: the form offers to
	// retry the loop, or to open the run, and won't start a second run.
	let unlooped = $state<{
		runId: string;
		prompt: string;
		loop: LoopFields;
		verify: VerifyFields | null;
		path: string;
		why: string;
	} | null>(null);
	// Bound from WorkspaceField — the short label ("new · jj", "my-alias",
	// basename of path). Used on the Start button during the resolving stage
	// so the user sees WHICH workspace is being created without bloating the
	// button to "Creating workspace…" (which wrapped to a second line).
	let workspaceSummary = $state('');
	// Submit goes through two HTTP calls so the UI can show progress per
	// stage: 'resolving' creates the workspace (slow, ~5-30s when the backend
	// has to materialize one),
	// 'starting' fires the actual run (fast). Idle when nothing in flight.
	let stage = $state<'idle' | 'resolving' | 'starting'>('idle');
	const busy = $derived(stage !== 'idle');
	const errText = (e: unknown) => (e instanceof Error ? e.message : String(e));
	let error = $state('');
	let focused = $state(false);
	// Set once the operator edits any field; keeps the composer expanded on blur
	// so a half-written run isn't collapsed away. Cleared on submit/reset.
	let dirty = $state(false);
	let taEl = $state<HTMLTextAreaElement>();
	let formEl = $state<HTMLFormElement>();
	let voiceBtn = $state<VoiceButton>();
	let voiceActive = $state(false);
	let voiceInterim = $state('');
	let voiceError = $state('');
	let voiceAnchor: { start: number; end: number } | null = null;
	let isMac = $state(false);
	onMount(() => {
		isMac = /Mac|iP(hone|ad|od)/.test(navigator.userAgent);
	});

	// "New run like this": consume a prefill handed over by a dashboard run's
	// overflow menu. An $effect (not just onMount) so it fires even when the
	// composer is ALREADY mounted on the same page — the common case, since the
	// item is dashboard-only. peek to react, take to consume exactly once; dirty +
	// focus keep the composer expanded so the pre-filled run is visible and
	// editable rather than collapsed to the resting bar. Workspace is intentionally
	// not prefilled (see runPrefill): a variation gets a fresh workspace.
	$effect(() => {
		if (!peekRunPrefill()) return; // track; nothing pending
		const p = takeRunPrefill();
		if (!p) return;
		setMode(p.interactive ? 'interactive' : 'autonomous');
		text = p.task;
		title = p.title;
		llm = p.llm;
		dirty = true;
		taEl?.focus();
	});

	const voiceVisible = $derived(serverSettings.voice.enabled && auth.authed);
	const interactive = $derived(mode === 'interactive');
	// Resting state is a single-line bar; expands while focused or once edited
	// (dirty, an option chosen or its form open), so blurring a partially-filled
	// form doesn't fold it shut.
	// Phone: the expanded form is a bottom sheet; tapping its scrim (or Escape)
	// folds it back to the resting bar and keeps the draft.
	let folded = $state(false);
	const composing = $derived(
		dirty || voiceActive || text.trim().length > 0 || !!options.open || !!options.verify || !!options.loop || !!unlooped
	);
	const expanded = $derived(!folded && (focused || composing));

	// Back folds the sheet (a picker open inside it closes first).
	closeOnBack(
		() => expanded,
		() => fold()
	);

	function onFormClick(e: MouseEvent) {
		if (!expanded) {
			// Clicking anywhere on the resting bar (including its outer padding)
			// expands the composer and focuses the task box; controls keep theirs.
			const t = e.target as Element | null;
			if (!t || t.closest('button, a, input, select, textarea, label')) return;
			focused = true;
			folded = false;
			taEl?.focus();
			return;
		}
		if (!viewport.isPhone || e.target !== formEl) return;
		if (e.clientY < formEl.getBoundingClientRect().top) fold();
	}
	function onFormKey(e: KeyboardEvent) {
		if (e.key === 'Escape' && viewport.isPhone && !e.defaultPrevented && !voiceActive) fold();
	}

	// Grow the expanded task textarea smoothly with content (no manual resize handle).
	$effect(() => {
		void text;
		const isExp = expanded;
		void tick().then(() => {
			if (!taEl) return;
			if (!isExp) {
				taEl.style.height = '';
				return;
			}
			taEl.style.height = 'auto';
			taEl.style.height = `${taEl.scrollHeight}px`;
		});
	});

	function startVoiceFromCollapsed(e: MouseEvent) {
		e.stopPropagation();
		focused = true;
		folded = false;
		void tick().then(() => {
			voiceBtn?.start();
		});
	}

	function onVoiceStart() {
		if (taEl && document.activeElement === taEl) {
			voiceAnchor = { start: taEl.selectionStart ?? text.length, end: taEl.selectionEnd ?? text.length };
		} else {
			voiceAnchor = { start: text.length, end: text.length };
		}
	}

	function onVoiceTranscript(spoken: string) {
		const selStart =
			taEl && document.activeElement === taEl
				? (taEl.selectionStart ?? text.length)
				: (voiceAnchor?.start ?? text.length);
		const selEnd =
			taEl && document.activeElement === taEl
				? (taEl.selectionEnd ?? selStart)
				: (voiceAnchor?.end ?? selStart);
		voiceAnchor = null;
		const { text: next, caret } = insertTranscript(text, selStart, selEnd, spoken);
		text = next;
		dirty = true;
		void tick().then(() => {
			if (!taEl) return;
			taEl.focus();
			taEl.setSelectionRange(caret, caret);
		});
	}
	function fold() {
		voiceBtn?.cancel();
		voiceActive = false;
		voiceInterim = '';
		folded = true;
		focused = false;
		(document.activeElement as HTMLElement | null)?.blur();
	}

	// A press on the form's own non-focusable space (a heading, the gap between
	// controls, a panel's padding) moves the focus to <body>: focusout comes
	// with no relatedTarget, which isn't the focus leaving the form. The next
	// press outside is, though no focusout follows it then.
	let pressedInside = false;
	$effect(() => {
		const onDown = (e: PointerEvent) => {
			pressedInside = !!formEl?.contains(e.target as Node);
			if (!pressedInside && !formEl?.contains(document.activeElement)) focused = false;
		};
		document.addEventListener('pointerdown', onDown, true);
		return () => document.removeEventListener('pointerdown', onDown, true);
	});
	function onFocusOut(e: FocusEvent) {
		const form = e.currentTarget as HTMLElement;
		const next = e.relatedTarget as Node | null;
		if (next ? !form.contains(next) : !pressedInside) focused = false;
	}

	function setMode(m: 'autonomous' | 'interactive') {
		mode = m;
		if (m === 'interactive') {
			options.verify = options.loopVerify = null; // an interactive root never concludes
			if (options.open === 'verify') options.close();
		}
		taEl?.focus(); // keep the cursor where you were typing
	}

	// One submit key for both modes: Cmd/Ctrl+Enter. Plain Enter is always a
	// newline, so multi-line tasks/messages aren't fired off half-written.
	function onTaskKey(e: KeyboardEvent) {
		if (e.key !== 'Enter' || e.isComposing) return;
		if (e.metaKey || e.ctrlKey) {
			e.preventDefault();
			formEl?.requestSubmit();
		}
	}

	// A leading /verify or /loop opens that option's form, as in a composer
	// card (MessageBox), and is removed from the task.
	function onTaskInput() {
		voiceBtn?.clearError();
		voiceError = '';
		const rest = options.slash(text);
		if (typeof rest === 'string') text = rest;
	}

	async function submit(e: Event) {
		e.preventDefault();
		voiceBtn?.clearError();
		voiceError = '';
		// A shortcut opens its form rather than starting; a refused one (the hint
		// says why) doesn't start either.
		const rest = options.slash(text, true);
		if (typeof rest === 'string') {
			text = rest;
			return;
		}
		if (rest === false) return;
		// requestSubmit (Cmd/Ctrl+Enter) fires even while Start is disabled.
		if (busy || voiceActive || unlooped || !text.trim() || options.formOpen()) return;
		error = '';
		try {
			// Stage 1 (slow path only): pre-create the workspace when the spec
			// is `new:` / `anon:`. Materializing a workspace takes
			// 5-30s, so we want a visible "creating" stage. For other specs
			// (an existing workspace, a path) the resolve is a fast open — skip the
			// pre-create call entirely and let startRun's internal Resolve
			// handle it in one shot. No fake "creating" flash for sub-second
			// work.
			const wsSpec = workspace.trim() || '.';
			let wsForStart = wsSpec;
			if (wsSpec.startsWith('new:') || wsSpec.startsWith('anon:')) {
				stage = 'resolving';
				const { path } = await api.createWorkspace(wsSpec);
				wsForStart = path;
			}

			// Stage 2: start the run. For pre-created workspaces wsForStart
			// is an absolute path (fast open inside startRun); for other
			// specs it's the original spec (resolved server-side as before).
			// Title is optional in both modes; the server auto-titles from
			// the task / first message when left blank.
			stage = 'starting';
			const common = {
				title: title.trim() || undefined,
				llm: llm || undefined,
				workspace: wsForStart,
				briefings: briefings.length > 0 ? briefings : undefined
			};
			const { run_id } = interactive
				? await api.startRun({ interactive: true, message: text, ...common })
				: await api.startRun({
						task: text,
						...common,
						verify: options.verify ? verifyRequest(options.verify) : undefined
					});
			// Interactive: follow up in the conversation; autonomous: watch it on the overview.
			const path = interactive ? `/runs/${run_id}/chat` : `/runs/${run_id}`;
			if (options.loop) {
				const pending = {
					runId: run_id,
					prompt: options.loopPrompt.trim() || text,
					loop: options.loop,
					verify: interactive ? null : options.loopVerify,
					path,
					why: ''
				};
				try {
					await addRootLoop(api, run_id, pending.prompt, pending.loop, pending.verify, () => serverSettings.now());
				} catch (err) {
					unlooped = { ...pending, why: errText(err) };
					return;
				}
			}
			resetAndGo(path);
		} catch (err) {
			error = errText(err);
		} finally {
			stage = 'idle';
		}
	}

	async function retryLoop() {
		const u = unlooped;
		if (!u || busy) return;
		stage = 'starting';
		try {
			await addRootLoop(api, u.runId, u.prompt, u.loop, u.verify, () => serverSettings.now());
			resetAndGo(u.path);
		} catch (err) {
			unlooped = { ...u, why: errText(err) };
		} finally {
			stage = 'idle';
		}
	}

	function resetAndGo(path: string) {
		voiceBtn?.cancel();
		voiceActive = false;
		voiceInterim = '';
		voiceError = '';
		text = '';
		title = '';
		unlooped = null;
		options.reset();
		focused = false;
		dirty = false;
		goto(path);
	}
</script>

<!-- The click/keydown handlers expand the resting bar on edge click and fold
     the phone sheet (scrim tap, Escape); every control inside is a real input or button. -->
<!-- svelte-ignore a11y_no_noninteractive_element_interactions -->
<form
	class="card composer"
	class:expanded
	class:interactive
	class:recording={voiceActive}
	bind:this={formEl}
	onsubmit={submit}
	oninput={() => (dirty = true)}
	onfocusin={() => {
		focused = true;
		folded = false;
	}}
	onfocusout={onFocusOut}
	onclick={onFormClick}
	onkeydown={onFormKey}
>
	{#if expanded}
		<div class="head">
			<span class="mode-title">
				<!-- Same icons as the mode switcher below so the heading reads as
				     a labelled badge of the current run mode (visually echoes the
				     selected pill). Color is inherited via the .interactive
				     ancestor rule so it tints with the run mode. -->
				{#if interactive}
					<ChatCircleTextIcon size={15} weight="bold" />
				{:else}
					<CpuIcon size={15} weight="bold" />
				{/if}
				{interactive ? 'Interactively Driven Run' : 'Autonomous Run'}
			</span>
		</div>
		<input
			class="title"
			bind:value={title}
			placeholder="Title — optional (auto)"
			onkeydown={(e) => {
				if (e.key === 'Enter') {
					e.preventDefault();
					taEl?.focus();
				}
			}}
		/>
	{/if}
	<div class="task-row" class:collapsed={!expanded}>
		<textarea
			class="task"
			class:collapsed={!expanded}
			bind:this={taEl}
			bind:value={text}
			rows={expanded ? 3 : 1}
			placeholder={voiceActive && !text
				? 'Listening…'
				: interactive
					? 'Message the agent to start a chat…'
					: 'Start a run…'}
			onkeydown={onTaskKey}
			oninput={onTaskInput}
		></textarea>
		{#if !expanded && voiceVisible}
			<button
				type="button"
				class="collapsed-mic"
				aria-label="Voice input"
				title="Voice input — click to dictate"
				onmousedown={(e) => e.preventDefault()}
				onclick={startVoiceFromCollapsed}
			>
				<MicrophoneIcon size={16} />
			</button>
		{/if}
	</div>
	{#if expanded && voiceInterim}
		<p class="voice-preview" role="status" aria-live="polite">{voiceInterim}</p>
	{/if}
	{#if expanded}
		<div class="run-opts">
			<ComposerOptions
				composer={options}
				onclose={() => taEl?.focus()}
				withPrompt
				withSendNow={false}
				promptPlaceholder={interactive ? 'Default: the opening message' : 'Default: the task'}
				loopTitle="Repeat a prompt to the root agent"
				adders={{ verify: interactive ? null : 'Verify the result', loop: 'Repeat a prompt' }}
			/>
		</div>
		<div class="footer">
			<div class="modes" role="group" aria-label="Run mode">
				<button
					type="button"
					class:on={!interactive}
					title="Autonomous — the agent runs the task to completion on its own"
					aria-label="Autonomous run"
					onmousedown={(e) => e.preventDefault()}
					onclick={() => setMode('autonomous')}><CpuIcon size={16} /></button
				>
				<button
					type="button"
					class:on={interactive}
					title="Interactive — drive the agent in a chat"
					aria-label="Interactive run"
					onmousedown={(e) => e.preventDefault()}
					onclick={() => setMode('interactive')}><ChatCircleTextIcon size={16} /></button
				>
			</div>
			<WorkspaceField
				bind:value={workspace}
				bind:summary={workspaceSummary}
				{interactive}
				ondirty={() => (dirty = true)}
			/>
			<ModelSelect bind:value={llm} onpick={() => taEl?.focus()} />
			<BriefingSelect bind:selected={briefings} ondirty={() => (dirty = true)} />
			<!-- Button label varies by stage. Idle: action verb + keycap hint.
			     Resolving: just the workspace summary (e.g. "new · jj") —
			     the spinner conveys "in progress" so the text doesn't need
			     a verb, and keeping it short prevents the button from
			     wrapping to a second line. Starting: brief action word
			     before navigation. -->
			<div class="submit-actions">
				<VoiceButton
					bind:this={voiceBtn}
					bind:active={voiceActive}
					bind:interim={voiceInterim}
					bind:error={voiceError}
					disabled={busy || !!unlooped}
					onStart={onVoiceStart}
					onTranscript={onVoiceTranscript}
				/>
				<button class="primary start" class:interactive disabled={busy || voiceActive || !!unlooped || !text.trim()}>
					<span>
						{#if stage === 'resolving'}
							{workspaceSummary || 'workspace'}
						{:else if stage === 'starting'}
							{interactive ? 'Sending…' : 'Starting…'}
						{:else}
							{interactive ? 'Send' : 'Start'}
						{/if}
					</span>
					{#if busy}
						<span class="spin"><CircleNotchIcon size={14} weight="bold" /></span>
					{:else}
						<kbd class="kbd">
							{#if isMac}<CommandIcon size={13} weight="bold" />{:else}Ctrl{/if}
							<KeyReturnIcon size={13} weight="bold" />
						</kbd>
					{/if}
				</button>
			</div>
		</div>
	{/if}
	{#if voiceError}
		<p class="err voice-err" role="alert">
			<span>{voiceError}</span>
			<button
				type="button"
				class="dismiss-err"
				aria-label="Dismiss voice error"
				onclick={() => {
					voiceBtn?.clearError();
					voiceError = '';
				}}>×</button
			>
		</p>
	{/if}
	{#if unlooped}
		<div class="unlooped" role="alert">
			<p class="err">The run started, but its loop wasn't set: {unlooped.why}</p>
			<div class="unlooped-actions">
				<button type="button" onclick={() => unlooped && resetAndGo(unlooped.path)}>Open the run</button>
				<button type="button" class="primary" onclick={retryLoop} disabled={busy}>Retry the loop</button>
			</div>
		</div>
	{/if}
	{#if error}<p class="err" role="alert">{error}</p>{/if}
</form>

<style>
	/* One integrated input surface: title + textarea + controls share the box,
	   and the box border is the focus ring (color only, so nothing shifts). */
	.composer {
		padding: 0.7rem 0.85rem 0.6rem;
		border-radius: 14px;
		border-color: color-mix(in srgb, var(--text-dim) 26%, var(--border));
		box-shadow: 0 1px 2px rgb(0 0 0 / 0.18);
		transition: border-color 0.14s ease, box-shadow 0.14s ease;
	}
	/* Resting bar: single-line flex row with an optional subtle voice trigger on the right. */
	.composer:not(.expanded) {
		padding: 0.3rem 0.45rem 0.3rem 0.85rem;
		cursor: text;
	}
	.composer.expanded:focus-within {
		border-color: color-mix(in srgb, var(--accent) 65%, var(--border));
	}
	.composer.interactive.expanded:focus-within {
		border-color: color-mix(in srgb, var(--chat) 65%, var(--border));
	}
	.composer.expanded.recording {
		border-color: color-mix(in srgb, var(--err) 55%, var(--border));
	}
	/* Header: the mode toggle (icons) + a descriptive title naming the mode, so
	   the icons are self-explanatory. */
	.head {
		display: flex;
		align-items: center;
		gap: 0.6rem;
		margin-bottom: 0.35rem;
	}
	.mode-title {
		display: inline-flex;
		align-items: center;
		gap: 0.35rem;
		font-size: var(--fs-sm);
		font-weight: 500;
		letter-spacing: 0.01em;
		color: var(--accent);
	}
	.interactive .mode-title {
		color: var(--chat);
	}
	/* Outrank app.css's global `input:not([type='checkbox']):not([type='radio'])`
	   so the title sits seamlessly inside the composer card without a nested box. */
	.composer.expanded input.title:not([type='checkbox']):not([type='radio']) {
		background: transparent;
		border: none;
		border-bottom: 1px solid color-mix(in srgb, var(--border) 55%, transparent);
		border-radius: 0;
		font-size: var(--fs-lg);
		font-weight: 500;
		color: var(--text-strong);
		padding: 0.15rem 0 0.45rem;
		margin-bottom: 0.45rem;
		box-shadow: none;
	}
	.composer.expanded input.title:not([type='checkbox']):not([type='radio']):focus,
	.composer.expanded input.title:not([type='checkbox']):not([type='radio']):focus-visible {
		outline: none;
		border-bottom-color: color-mix(in srgb, var(--text-dim) 45%, var(--border));
		box-shadow: none;
	}
	.title::placeholder {
		color: var(--text-dim);
		font-weight: 400;
	}
	.task-row {
		display: flex;
		align-items: center;
		gap: 0.4rem;
	}
	.composer textarea.task {
		background: transparent;
		border: none;
		border-radius: 0;
		padding: 0.15rem 0;
		resize: none;
		line-height: 1.5;
		box-shadow: none;
	}
	.composer:not(.expanded) textarea.task {
		padding: 0.4rem 0;
	}
	.composer textarea.task:focus,
	.composer textarea.task:focus-visible {
		outline: none;
		border: none;
		box-shadow: none;
	}
	.task.collapsed {
		overflow: hidden;
	}
	.composer.expanded textarea.task {
		min-height: 4.25rem;
		max-height: 18rem;
		overflow-y: auto;
		margin-bottom: 0.45rem;
	}
	.collapsed-mic {
		display: inline-flex;
		align-items: center;
		justify-content: center;
		flex-shrink: 0;
		width: 2rem;
		height: 2rem;
		padding: 0;
		border-radius: var(--radius-pill);
		background: none;
		border: 1px solid transparent;
		color: var(--text-dim);
		cursor: pointer;
		transition: color 0.12s ease, border-color 0.12s ease, background-color 0.12s ease;
	}
	@media (hover: hover) {
		.collapsed-mic:hover {
			color: var(--text);
			background: var(--bg-elev2);
			border-color: var(--border);
		}
	}
	.run-opts:has(> :global(*)) {
		margin-bottom: 0.5rem;
	}
	.footer {
		display: flex;
		align-items: center;
		gap: 0.35rem;
		flex-wrap: wrap;
		padding-top: 0.55rem;
		border-top: 1px solid color-mix(in srgb, var(--border) 60%, transparent);
	}
	@media (min-width: 641px) {
		.footer {
			flex-wrap: nowrap;
		}
		.footer > :global(.wrap) {
			min-width: 0;
			flex: 0 1 auto;
		}
		.footer > :global(.wrap > .trigger) {
			max-width: 100%;
		}
	}
	.modes {
		display: inline-flex;
		align-items: center;
		flex-shrink: 0;
		gap: 0.1rem;
		height: 2rem;
		background: var(--bg);
		border: 1px solid var(--border);
		border-radius: var(--radius-pill);
		padding: 0.12rem;
	}
	.modes button {
		display: inline-flex;
		align-items: center;
		justify-content: center;
		height: 1.65rem;
		min-height: 0;
		background: none;
		border: none;
		border-radius: var(--radius-pill);
		padding: 0 0.5rem;
		color: var(--text-dim);
		cursor: pointer;
	}
	.modes button.on {
		background: var(--bg-elev2);
		color: var(--text);
	}
	.interactive .modes button.on {
		color: var(--chat);
	}
	.submit-actions {
		margin-left: auto;
		display: inline-flex;
		align-items: center;
		gap: 0.4rem;
		flex-shrink: 0;
	}
	.start {
		display: inline-flex;
		align-items: center;
		justify-content: center;
		gap: 0.4rem;
		height: 2rem;
		padding: 0 0.75rem;
		border-radius: var(--radius-pill);
		font-size: var(--fs-sm);
		font-weight: 500;
		transition: background-color 0.14s ease, border-color 0.14s ease, color 0.14s ease, opacity 0.14s ease;
	}
	.start:disabled {
		background: var(--bg-elev2);
		border-color: var(--border);
		color: var(--text-dim);
		opacity: 0.7;
	}
	.voice-preview {
		margin: 0 0 0.5rem;
		padding: 0.35rem 0.6rem;
		border-radius: var(--radius-sm);
		background: color-mix(in srgb, var(--bg-elev2) 70%, transparent);
		color: var(--text);
		font-size: var(--fs-md);
		line-height: 1.45;
		white-space: pre-wrap;
		word-break: break-word;
	}
	.voice-err {
		display: flex;
		align-items: center;
		gap: 0.4rem;
	}
	.dismiss-err {
		background: none;
		border: none;
		color: inherit;
		cursor: pointer;
		padding: 0 0.25rem;
		font-size: var(--fs-md);
		line-height: 1;
		min-height: 0;
	}
	/* Submit spinner: occupies the trailing keycap's slot, so the button keeps
	   its idle width (no long text, no layout shift). Uses app.css's shared
	   @keyframes spin; just adds inline-flex layout + a faster spin. */
	.spin {
		display: inline-flex;
		animation: spin 0.8s linear infinite;
	}
	.start.interactive:not(:disabled) {
		background: var(--chat);
		border-color: var(--chat);
		color: var(--on-accent);
	}
	/* Keycap reads off the button's own text color, so it adapts to both the
	   accent (autonomous) and teal (chat) button backgrounds. */
	.kbd {
		display: inline-flex;
		align-items: center;
		gap: 0.1rem;
		font-size: var(--fs-xs);
		line-height: 1;
		padding: 0.14rem 0.3rem;
		border-radius: var(--radius-xs);
		background: color-mix(in srgb, currentColor 18%, transparent);
	}
	.err {
		font-size: var(--fs-md);
		margin: 0.5rem 0 0;
	}
	.unlooped-actions {
		display: flex;
		justify-content: flex-end;
		gap: 0.5rem;
		margin-top: 0.4rem;
	}

	/* Phone: expanded, the form is a bottom sheet over a scrim. Its footer (the
	   pickers and Start) is a sticky action row, so with the keyboard up the
	   fields scroll under it and Start stays reachable. --app-h is the visual
	   viewport while a keyboard is open (see app.css); the bottom offset lifts
	   the sheet above an iOS keyboard, where 100dvh does not shrink. */
	@media (max-width: 640px) {
		.composer.expanded {
			position: fixed;
			z-index: 30;
			inset: auto 0 calc(100dvh - var(--app-h, 100dvh)) 0;
			max-height: calc(var(--app-h, 100dvh) - var(--bar-h));
			overflow-y: auto;
			overscroll-behavior: contain;
			padding: var(--sp-4) var(--gutter) 0;
			border-width: 1px 0 0;
			border-radius: var(--sheet-radius) var(--sheet-radius) 0 0;
			box-shadow: 0 0 0 100vmax var(--scrim);
		}
		/* Transparent tap catcher over the scrim: a tap there lands on the form
		   (see onFormClick) instead of the run list behind it. */
		.composer.expanded::before {
			content: '';
			position: fixed;
			inset: 0;
			z-index: -1;
		}
		.head {
			margin-bottom: var(--sp-2);
		}
		.composer.expanded input.title:not([type='checkbox']):not([type='radio']) {
			padding: 0 0 var(--sp-2);
			margin-bottom: var(--sp-2);
		}
		.composer.expanded textarea.task {
			min-height: 5.5rem;
			max-height: min(18rem, 30dvh);
			margin-bottom: var(--sp-2);
		}
		.collapsed-mic {
			width: var(--tap);
			height: var(--tap);
		}
		.footer {
			position: sticky;
			bottom: 0;
			gap: var(--sp-2);
			margin-inline: calc(-1 * var(--gutter));
			padding: var(--sp-2) var(--gutter) var(--sp-3);
			background: var(--bg-elev);
			border-top: 1px solid var(--border);
		}
		/* Two pickers per row; Start gets its own full-width row. */
		.footer > :global(.wrap) {
			flex: 1 1 9rem;
			min-width: 0;
		}
		.footer > :global(.wrap > .trigger) {
			width: 100%;
			height: var(--tap);
		}
		.modes {
			height: var(--tap);
		}
		.modes button {
			position: relative;
			height: 36px;
			min-height: 36px;
			min-width: var(--tap);
			justify-content: center;
		}
		.modes button::after {
			content: '';
			position: absolute;
			inset: -4px 0;
		}
		.submit-actions {
			flex-basis: 100%;
			margin-left: 0;
			gap: var(--sp-2);
		}
		.start {
			flex: 1;
			height: var(--tap);
			font-size: var(--fs-body);
		}
		.kbd {
			display: none;
		}
		/* The pickers' menus are bottom sheets too, over the form. The trigger's
		   ::after catches taps on their scrim, so a tap there closes the menu
		   (the trigger toggles it) instead of reaching the control underneath. */
		.footer :global(.wrap > .menu) {
			position: fixed;
			z-index: 32;
			inset: auto 0 calc(100dvh - var(--app-h, 100dvh)) 0;
			min-width: 0;
			max-width: none;
			max-height: calc(var(--app-h, 100dvh) * 0.7);
			overflow-y: auto;
			overscroll-behavior: contain;
			padding: 0 var(--sheet-pad-x, var(--sp-2)) var(--sp-3);
			background: var(--bg-elev);
			border: 1px solid var(--border);
			border-bottom: none;
			border-radius: var(--sheet-radius) var(--sheet-radius) 0 0;
			box-shadow: 0 0 0 100vmax var(--scrim);
		}
		/* Sheet header (in each picker's markup): handle, title and a Done that
		   stays in view while the sheet scrolls. */
		.footer :global(.wrap > .menu > .sheet-head) {
			position: sticky;
			top: 0;
			z-index: 1;
			display: flex;
			align-items: center;
			justify-content: space-between;
			margin-inline: calc(-1 * var(--sheet-pad-x, var(--sp-2)));
			padding: var(--sp-4) calc(var(--gutter) - var(--sp-3)) var(--sp-2) var(--gutter);
			background: var(--bg-elev);
			font-size: var(--fs-md);
			font-weight: 600;
		}
		.footer :global(.wrap > .menu > .sheet-head::before) {
			content: '';
			position: absolute;
			top: var(--sp-2);
			left: calc(50% - 16px);
			width: 32px;
			height: 4px;
			border-radius: 2px;
			background: var(--border);
		}
		.footer :global(.wrap > .menu > .sheet-head > .done) {
			padding: 0 var(--sp-3);
			background: none;
			border: none;
			color: var(--accent);
			font-weight: 600;
		}
		.footer :global(.wrap:has(> .menu) > .trigger::after) {
			content: '';
			position: fixed;
			inset: 0;
			z-index: 31;
		}
	}
</style>
