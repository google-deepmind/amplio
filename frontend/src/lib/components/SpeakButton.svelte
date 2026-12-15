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
	import { SpeakerHighIcon, StopIcon } from 'phosphor-svelte';
	import { auth } from '#lib/auth.svelte.ts';
	import { serverSettings } from '#lib/serverSettings.svelte.ts';
	import { tts } from '#lib/ttsState.svelte.ts';

	let {
		key,
		text,
		size = 13
	}: {
		key: string;
		text: string;
		size?: number;
	} = $props();

	const visible = $derived(serverSettings.voice.tts.enabled && auth.authed);
	const active = $derived(tts.isActive(key));
</script>

{#if visible}
	<button
		type="button"
		class="speak"
		class:active
		title={active ? 'Stop reading' : 'Listen to response'}
		aria-label={active ? 'Stop reading' : 'Listen to response'}
		aria-pressed={active}
		onclick={() => tts.toggle(key, text)}
	>
		{#if active}
			<StopIcon {size} weight="fill" />
		{:else}
			<SpeakerHighIcon {size} />
		{/if}
	</button>
{/if}

<style>
	.speak {
		display: inline-flex;
		align-items: center;
		justify-content: center;
		background: none;
		border: none;
		color: var(--text-dim);
		cursor: pointer;
		padding: 0.15rem;
		line-height: 1;
		border-radius: var(--radius-xs);
		min-height: 0;
		transition: color 0.12s ease;
	}
	@media (hover: hover) {
		.speak:hover {
			color: var(--text);
		}
	}
	.speak.active {
		color: var(--accent);
	}
</style>
