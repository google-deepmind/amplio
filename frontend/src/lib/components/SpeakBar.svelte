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
	import { PauseIcon, PlayIcon, SparkleIcon, XIcon } from 'phosphor-svelte';
	import { serverSettings } from '#lib/serverSettings.svelte.ts';
	import { ttsPlayer } from '#lib/ttsPlayer.svelte.ts';
	import { formatPlaybackClock } from '#lib/ttsPcm.ts';
	import Spinner from './Spinner.svelte';

	let { key }: { key: string } = $props();

	const active = $derived(ttsPlayer.activeKey === key && ttsPlayer.status !== 'idle');
	const clock = $derived(formatPlaybackClock(ttsPlayer.elapsedSec));
	const rateLabel = $derived(ttsPlayer.rate === 1 ? '1×' : `${ttsPlayer.rate}×`);
	const briefAvailable = $derived(serverSettings.voice.tts.brief);
</script>

{#if active}
	{#if ttsPlayer.status === 'error'}
		<div class="tts-bar err-bar" role="alert">
			<span class="err-text">{ttsPlayer.error}</span>
			<button type="button" class="pill-btn" onclick={() => ttsPlayer.retry()}>Retry</button>
			<button type="button" class="close-btn" aria-label="Dismiss audio error" onclick={() => ttsPlayer.stop()}>
				<XIcon size={12} weight="bold" />
			</button>
		</div>
	{:else}
		<div class="tts-bar" role="region" aria-label="Audio playback">
			{#if ttsPlayer.status === 'loading'}
				<span class="play-btn loading" aria-hidden="true">
					<Spinner size={12} />
				</span>
				<span class="status-label">
					{ttsPlayer.mode === 'brief' ? 'Summarizing…' : 'Preparing…'}
				</span>
			{:else}
				<button
					type="button"
					class="play-btn"
					aria-label={ttsPlayer.status === 'playing' ? 'Pause' : 'Resume'}
					title={ttsPlayer.status === 'playing' ? 'Pause' : 'Resume'}
					onclick={() => ttsPlayer.togglePause()}
				>
					{#if ttsPlayer.status === 'playing'}
						<PauseIcon size={11} weight="fill" />
					{:else}
						<PlayIcon size={11} weight="fill" />
					{/if}
				</button>
				<span class="eq" class:live={ttsPlayer.status === 'playing'} aria-hidden="true">
					<i></i><i></i><i></i>
				</span>
				<span class="clock mono">{clock}</span>
			{/if}

			{#if briefAvailable}
				<span class="seg" role="group" aria-label="Reading mode">
					<button
						type="button"
						class:on={ttsPlayer.mode === 'direct'}
						aria-pressed={ttsPlayer.mode === 'direct'}
						title="Direct read (cleans Markdown & skips code)"
						onclick={() => ttsPlayer.setMode('direct')}
					>
						Direct
					</button>
					<button
						type="button"
						class:on={ttsPlayer.mode === 'brief'}
						aria-pressed={ttsPlayer.mode === 'brief'}
						title="Conversational colleague summary (great for tables & code)"
						onclick={() => ttsPlayer.setMode('brief')}
					>
						<SparkleIcon size={10} weight="fill" />
						Brief
					</button>
				</span>
			{/if}

			<button
				type="button"
				class="pill-btn mono"
				title="Playback speed"
				aria-label={`Playback speed ${rateLabel}`}
				onclick={() => ttsPlayer.cycleRate()}
			>
				{rateLabel}
			</button>

			<select
				class="voice-pick"
				aria-label="Voice"
				title="Voice"
				value={ttsPlayer.voice}
				onchange={(e) => ttsPlayer.setVoice(e.currentTarget.value)}
			>
				{#each ttsPlayer.voiceOptions as opt}
					<option value={opt.id}>{opt.label}</option>
				{/each}
			</select>

			<button
				type="button"
				class="close-btn"
				aria-label="Stop playback"
				title="Stop"
				onclick={() => ttsPlayer.stop()}
			>
				<XIcon size={12} weight="bold" />
			</button>
		</div>
	{/if}
{/if}

<style>
	.tts-bar {
		display: inline-flex;
		align-items: center;
		flex-wrap: wrap;
		gap: 0.4rem;
		max-width: 100%;
		margin-bottom: 0.55rem;
		padding: 0.25rem 0.35rem 0.25rem 0.28rem;
		border-radius: var(--radius-pill);
		background: var(--bg-elev);
		border: 1px solid color-mix(in srgb, var(--accent) 30%, var(--border));
		font-size: var(--fs-xs);
		color: var(--text);
		box-shadow: 0 1px 3px rgb(0 0 0 / 0.22);
	}
	.tts-bar.err-bar {
		border-color: color-mix(in srgb, var(--err) 50%, var(--border));
		padding-left: 0.65rem;
		color: var(--err);
	}
	.err-text {
		font-size: var(--fs-xs);
	}
	.play-btn {
		display: inline-flex;
		align-items: center;
		justify-content: center;
		width: 1.55rem;
		height: 1.55rem;
		min-height: 0;
		padding: 0;
		border-radius: var(--radius-pill);
		border: none;
		background: var(--accent);
		color: var(--on-accent);
		cursor: pointer;
		flex-shrink: 0;
		transition: filter 0.12s ease;
	}
	.play-btn.loading {
		background: var(--bg-elev2);
		color: var(--accent);
		cursor: default;
	}
	@media (hover: hover) {
		.play-btn:not(.loading):hover {
			filter: brightness(1.08);
		}
	}
	.status-label {
		color: var(--text-dim);
		padding-right: 0.15rem;
	}
	.eq {
		display: inline-flex;
		align-items: flex-end;
		gap: 2px;
		height: 11px;
		padding: 0 1px;
	}
	.eq i {
		display: block;
		width: 2px;
		height: 4px;
		border-radius: 1px;
		background: var(--accent);
		opacity: 0.5;
	}
	.eq.live i {
		opacity: 0.95;
		animation: eq-bounce 0.85s ease-in-out infinite;
	}
	.eq.live i:nth-child(2) {
		animation-delay: 0.18s;
	}
	.eq.live i:nth-child(3) {
		animation-delay: 0.36s;
	}
	@keyframes eq-bounce {
		0%, 100% { height: 3px; }
		50% { height: 11px; }
	}
	.clock {
		font-variant-numeric: tabular-nums;
		color: var(--text-dim);
		min-width: 2rem;
	}
	.seg {
		display: inline-flex;
		background: var(--bg);
		border: 1px solid var(--border);
		border-radius: var(--radius-pill);
		padding: 1px;
	}
	.seg button {
		display: inline-flex;
		align-items: center;
		gap: 0.2rem;
		height: 1.35rem;
		min-height: 0;
		padding: 0 0.48rem;
		border: none;
		border-radius: var(--radius-pill);
		background: transparent;
		color: var(--text-dim);
		font-size: var(--fs-xs);
		cursor: pointer;
		white-space: nowrap;
	}
	.seg button.on {
		background: var(--bg-elev2);
		color: var(--text-strong);
	}
	@media (hover: hover) {
		.seg button:not(.on):hover {
			color: var(--text);
		}
	}
	.pill-btn {
		display: inline-flex;
		align-items: center;
		justify-content: center;
		height: 1.45rem;
		min-height: 0;
		padding: 0 0.45rem;
		border-radius: var(--radius-pill);
		border: 1px solid var(--border);
		background: transparent;
		color: var(--text-dim);
		font-size: var(--fs-xs);
		cursor: pointer;
	}
	@media (hover: hover) {
		.pill-btn:hover {
			color: var(--text);
			border-color: var(--accent-dim);
		}
	}
	/* Outrank app.css's global `select { width: 100%; }` so the voice picker stays compact. */
	.tts-bar select.voice-pick {
		width: auto;
		max-width: 9.5rem;
		height: 1.45rem;
		min-height: 0;
		padding: 0 0.45rem;
		border-radius: var(--radius-pill);
		border: 1px solid var(--border);
		background: var(--bg);
		color: var(--text-dim);
		font-size: var(--fs-xs);
		cursor: pointer;
	}
	.tts-bar select.voice-pick:hover {
		color: var(--text);
		border-color: var(--accent-dim);
	}
	.close-btn {
		display: inline-flex;
		align-items: center;
		justify-content: center;
		width: 1.45rem;
		height: 1.45rem;
		min-height: 0;
		padding: 0;
		border-radius: var(--radius-pill);
		border: none;
		background: transparent;
		color: var(--text-dim);
		cursor: pointer;
	}
	@media (hover: hover) {
		.close-btn:hover {
			color: var(--text);
			background: var(--bg-elev2);
		}
	}

	@media (max-width: 640px) {
		.tts-bar {
			border-radius: var(--radius-md);
			padding: 0.35rem 0.45rem;
			gap: 0.35rem;
		}
		.play-btn {
			width: 2rem;
			height: 2rem;
		}
		.seg button,
		.pill-btn,
		.tts-bar select.voice-pick,
		.close-btn {
			height: 1.85rem;
		}
		.close-btn {
			width: 1.85rem;
			margin-left: auto;
		}
	}
</style>
