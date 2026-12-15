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
	import { onDestroy } from 'svelte';
	import { MicrophoneIcon, StopIcon, XIcon } from 'phosphor-svelte';
	import { auth } from '#lib/auth.svelte.ts';
	import { serverSettings } from '#lib/serverSettings.svelte.ts';
	import type { VoiceRecorder } from '#lib/voiceRecorder.svelte.ts';
	import Spinner from './Spinner.svelte';

	let {
		onTranscript,
		onStart,
		disabled = false,
		active = $bindable(false),
		interim = $bindable(''),
		error = $bindable('')
	}: {
		onTranscript: (text: string) => void;
		// Called just before recording starts (e.g. snapshot cursor selection).
		onStart?: () => void;
		disabled?: boolean;
		active?: boolean;
		interim?: string;
		error?: string;
	} = $props();

	let recorder = $state<VoiceRecorder | null>(null);
	let loading = $state(false);
	let loadError = $state('');
	let recorderPromise: Promise<VoiceRecorder> | null = null;
	let loadGen = 0;
	let destroyed = false;

	const visible = $derived(serverSettings.voice.enabled && auth.authed);
	const recState = $derived(recorder ? recorder.state : loading ? 'connecting' : 'idle');
	const recActive = $derived(recState !== 'idle');
	const clock = $derived.by(() => {
		const secs = Math.floor((recorder?.elapsedMs ?? 0) / 1000);
		return `${Math.floor(secs / 60)}:${String(secs % 60).padStart(2, '0')}`;
	});
	// Visual pulse scale from RMS level [0..1].
	const dotScale = $derived(0.85 + Math.min(1, recorder?.level ?? 0) * 0.55);

	$effect(() => {
		active = recActive;
		interim = recorder?.interim ?? '';
		error = recorder?.error || loadError;
	});

	$effect(() => {
		if (!visible && recActive) {
			cancel();
		}
	});

	// Cancel recording on Escape in the bubble phase so popovers/pickers handle
	// Escape first, and never discard audio while finalizing ("Transcribing…").
	$effect(() => {
		if ((recState !== 'connecting' && recState !== 'recording') || typeof window === 'undefined') return;
		const onKeyDown = (e: KeyboardEvent) => {
			if (e.key === 'Escape' && !e.isComposing && !e.defaultPrevented) {
				// Let open native modal <dialog> elements handle Escape via their
				// default cancel action before cancelling dictation.
				if (document.querySelector('dialog[open]')) return;
				e.preventDefault();
				cancel();
			}
		};
		window.addEventListener('keydown', onKeyDown);
		return () => window.removeEventListener('keydown', onKeyDown);
	});

	onDestroy(() => {
		destroyed = true;
		loadGen++;
		recorder?.destroy();
	});

	function ensureRecorder(): Promise<VoiceRecorder> {
		if (recorder) return Promise.resolve(recorder);
		if (!recorderPromise) {
			recorderPromise = import('#lib/voiceRecorder.svelte.ts')
				.then((m) => {
					const r = new m.VoiceRecorder();
					if (destroyed) {
						r.destroy();
						return r;
					}
					recorder = r;
					return r;
				})
				.catch((err) => {
					recorderPromise = null;
					throw err;
				});
		}
		return recorderPromise;
	}

	async function startOrToggle() {
		if (recorder) {
			await recorder.toggle(onTranscript);
			return;
		}
		if (loading) {
			cancel();
			return;
		}
		const gen = ++loadGen;
		loading = true;
		loadError = '';
		try {
			const r = await ensureRecorder();
			if (destroyed || gen !== loadGen) return;
			loading = false;
			await r.toggle(onTranscript);
		} catch (err) {
			if (destroyed || gen !== loadGen) return;
			loading = false;
			loadError = err instanceof Error ? err.message : 'Failed to load voice recorder.';
		}
	}

	export function start() {
		if (recState === 'idle' && visible && !disabled) {
			onStart?.();
			void startOrToggle();
		}
	}

	export function cancel() {
		loadGen++;
		loading = false;
		loadError = '';
		recorder?.cancel();
	}

	export function clearError() {
		loadError = '';
		recorder?.clearError();
	}

	function handlePrimaryClick() {
		if (recState === 'idle') {
			onStart?.();
		}
		void startOrToggle();
	}
</script>

{#if visible}
	{#if recState === 'idle'}
		<button
			type="button"
			class="mic"
			aria-label="Voice input"
			title="Voice input — click to dictate"
			{disabled}
			onmousedown={(e) => e.preventDefault()}
			onclick={handlePrimaryClick}
		>
			<MicrophoneIcon size={16} />
		</button>
	{:else if recState === 'finalizing'}
		<span class="pill finalizing" role="status" aria-live="polite">
			<Spinner size={12} />
			<span>Transcribing…</span>
		</span>
	{:else}
		<div class="pill recording" role="group" aria-label="Recording voice input">
			<span class="dot" style:transform={`scale(${dotScale.toFixed(2)})`} aria-hidden="true"></span>
			<span class="clock mono">{recState === 'connecting' ? '…' : clock}</span>
			<button
				type="button"
				class="ctrl cancel"
				aria-label="Cancel voice input"
				title="Cancel (Esc)"
				onmousedown={(e) => e.preventDefault()}
				onclick={cancel}
			>
				<XIcon size={13} weight="bold" />
			</button>
			<button
				type="button"
				class="ctrl stop"
				aria-label="Stop and transcribe"
				title="Stop and transcribe"
				onmousedown={(e) => e.preventDefault()}
				onclick={handlePrimaryClick}
			>
				<StopIcon size={12} weight="fill" />
			</button>
		</div>
	{/if}
{/if}

<style>
	.mic {
		display: inline-flex;
		align-items: center;
		justify-content: center;
		flex-shrink: 0;
		width: 2rem;
		height: 2rem;
		padding: 0;
		border-radius: var(--radius-pill);
		background: none;
		border: 1px solid var(--border);
		color: var(--text-dim);
		cursor: pointer;
		transition: color 0.12s ease, border-color 0.12s ease, background-color 0.12s ease;
	}
	@media (hover: hover) {
		.mic:hover:not(:disabled) {
			color: var(--text);
			background: var(--bg-elev2);
			border-color: var(--accent-dim);
		}
	}
	.mic:disabled {
		opacity: 0.45;
		cursor: default;
	}
	.pill {
		display: inline-flex;
		align-items: center;
		gap: 0.25rem;
		height: 2rem;
		padding: 0 0.22rem 0 0.5rem;
		border-radius: var(--radius-pill);
		font-size: var(--fs-sm);
		flex-shrink: 0;
	}
	.pill.recording {
		background: var(--bg-elev2);
		border: 1px solid color-mix(in srgb, var(--err) 45%, var(--border));
		color: var(--text);
	}
	.pill.finalizing {
		padding: 0 0.65rem;
		background: var(--bg-elev2);
		border: 1px solid var(--border);
		color: var(--text-dim);
	}
	.dot {
		width: 0.44rem;
		height: 0.44rem;
		border-radius: 50%;
		background: var(--err);
		box-shadow: 0 0 0 2px color-mix(in srgb, var(--err) 22%, transparent);
		transition: transform 80ms ease-out;
		flex-shrink: 0;
	}
	.clock {
		font-size: var(--fs-xs);
		font-variant-numeric: tabular-nums;
		color: var(--text);
		min-width: 2.05rem;
		text-align: center;
	}
	.ctrl {
		display: inline-flex;
		align-items: center;
		justify-content: center;
		width: 1.5rem;
		height: 1.5rem;
		min-height: 0;
		padding: 0;
		border-radius: var(--radius-pill);
		border: none;
		cursor: pointer;
		transition: background-color 0.12s ease, color 0.12s ease, filter 0.12s ease;
	}
	.ctrl.stop {
		background: var(--err);
		color: var(--on-accent);
	}
	@media (hover: hover) {
		.ctrl.stop:hover {
			filter: brightness(1.08);
		}
		.ctrl.cancel:hover {
			color: var(--text);
			background: color-mix(in srgb, var(--text) 10%, transparent);
		}
	}
	.ctrl.cancel {
		background: transparent;
		color: var(--text-dim);
	}

	@media (max-width: 640px) {
		.mic {
			width: var(--tap);
			height: var(--tap);
		}
		.pill {
			height: var(--tap);
			padding: 0 0.35rem 0 0.7rem;
			gap: 0.35rem;
		}
		.ctrl {
			width: 2rem;
			height: 2rem;
			min-height: 0;
		}
	}
</style>
