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
	import { api, errorText } from '#lib/api.ts';
	import { auth } from '#lib/auth.svelte.ts';
	import { pageTitle } from '#lib/title.ts';
	import { formatLocalIso } from '#lib/time.ts';
	import { serverSettings } from '#lib/serverSettings.svelte.ts';
	import CopyButton from '#lib/components/CopyButton.svelte';
	import type { AboutInfo, TestLLMResult } from '#lib/types.ts';

	let info = $state<AboutInfo | null>(null);
	let loadErr = $state('');

	$effect(() => {
		void load();
	});
	async function load() {
		try {
			info = await api.getAbout();
			loadErr = '';
		} catch (e) {
			loadErr = errorText(e); // '' when unreachable (global banner covers it)
		}
	}

	const versionLine = $derived(
		info
			? [
					info.channel + (info.modified ? ' (dirty)' : ''),
					info.commit ? info.commit.slice(0, 12) : null,
					info.build_time ? formatLocalIso(info.build_time) : null,
					info.go_version
				]
					.filter(Boolean)
					.join(' · ')
			: ''
	);

	// Times show in the server's zone; say so when the browser's differs.
	const browserZone = Intl.DateTimeFormat().resolvedOptions().timeZone;
	const zoneLine = $derived.by(() => {
		const zone = serverSettings.timezone;
		if (!serverSettings.loaded) return '—';
		if (!zone) return `unknown to the server; times show in this browser's (${browserZone})`;
		if (!serverSettings.displayZone) return `${zone} (unknown to this browser; times show in ${browserZone})`;
		return zone === browserZone ? zone : `${zone} (this browser: ${browserZone})`;
	});

	// --- LLM tester ---
	let spec = $state('');
	let testing = $state(false);
	let result = $state<TestLLMResult | null>(null);
	let testErr = $state('');

	async function runTest() {
		const s = spec.trim();
		if (!s || testing) return;
		testing = true;
		result = null;
		testErr = '';
		try {
			result = await api.testLLM(s);
		} catch (e) {
			testErr = String(e);
		} finally {
			testing = false;
		}
	}
</script>

<svelte:head>
	<title>{pageTitle('About')}</title>
</svelte:head>

<div class="about">
	<h2>About this server</h2>

	{#if loadErr}
		<p class="err">{loadErr}</p>
	{:else if !info}
		<p class="dim">Loading…</p>
	{:else}
		<section class="card">
			<h3>Server</h3>
			<dl class="kv">
				<dt>version</dt>
				<dd class="mono">{versionLine}</dd>
				<dt>owner</dt>
				<dd class="mono">{info.owner || '—'}</dd>
				<dt>auth</dt>
				<dd class="mono">{info.auth_on ? 'token required for writes' : 'open (no token)'}</dd>
				<dt>time zone</dt>
				<dd class="mono">{zoneLine}</dd>
			</dl>
		</section>

		<section class="card">
			<h3>On-disk layout</h3>
			<dl class="kv">
				<dt>data dir</dt>
				<dd class="mono path">{info.data_dir} <CopyButton text={info.data_dir} /></dd>
				<dt>config</dt>
				<dd class="mono path">{info.config_path} <CopyButton text={info.config_path} /></dd>
				<dt>logs</dt>
				<dd class="mono path">{info.logs_dir} <CopyButton text={info.logs_dir} /></dd>
			</dl>
		</section>

		<section class="card">
			<h3>Models</h3>
			<dl class="kv">
				<dt>default</dt>
				<dd>
					{#if info.default_llm.spec}
						<span class="label">{info.default_llm.label}</span>
						<span class="mono spec">{info.default_llm.spec}</span>
					{:else}—{/if}
				</dd>
				<dt>menu</dt>
				<dd>
					{#if info.models.length}
						<ul class="models">
							{#each info.models as m (m.spec)}
								<li>
									<span class="label">{m.label}</span>
									<span class="mono spec">{m.spec}</span>
								</li>
							{/each}
						</ul>
					{:else}—{/if}
				</dd>
				<dt>system (hq)</dt>
				<dd>
					{#if info.system_llm_hq.spec}
						<span class="label">{info.system_llm_hq.label}</span>
						<span class="mono spec">{info.system_llm_hq.spec}</span>
					{:else}—{/if}
				</dd>
				<dt>system (fast)</dt>
				<dd>
					{#if info.system_llm_fast.spec}
						<span class="label">{info.system_llm_fast.label}</span>
						<span class="mono spec">{info.system_llm_fast.spec}</span>
					{:else}—{/if}
				</dd>
			</dl>
		</section>

		<section class="card">
			<h3>LLM tester</h3>
			<p class="dim small">
				Validate a model spec (<code>provider:model[?args]</code>) before starting a run —
				builds the provider and makes one trivial call. Catches typos, unknown providers, and
				auth/scope failures cheaply.
			</p>
			{#if auth.ready && !auth.authed}
				<p class="dim small">Sign in to run the tester (it makes a real LLM call).</p>
			{:else}
				<div class="tester">
					<input
						class="mono"
						placeholder="vertex-claude:claude-opus-4-8"
						bind:value={spec}
						onkeydown={(e) => {
							if (e.key === 'Enter') runTest();
						}}
					/>
					<button class="primary" onclick={runTest} disabled={testing || !spec.trim()}>
						{testing ? 'Testing…' : 'Test'}
					</button>
				</div>
				{#if testErr}
					<p class="err small">{testErr}</p>
				{:else if result}
					{#if result.ok}
						<p class="result ok small">
							✓ OK — model <span class="mono">{result.model_id}</span>, {result.latency_ms}ms
							{#if result.reply}· reply: <span class="mono">{result.reply}</span>{/if}
						</p>
					{:else}
						<p class="result bad small">✗ {result.error}</p>
					{/if}
				{/if}
			{/if}
		</section>
	{/if}
</div>

<style>
	.about {
		max-width: 52rem;
		margin: 0 auto;
		padding: 1.2rem;
		overflow-y: auto;
		display: flex;
		flex-direction: column;
		gap: 1rem;
	}
	h2 {
		margin: 0;
		font-size: var(--fs-xl);
	}
	h3 {
		margin: 0 0 0.6rem;
		font-size: var(--fs-lg);
	}
	.card {
		display: flex;
		flex-direction: column;
	}
	/* Label/value grid shared by the info panels (mirrors the run-overview kv). */
	.kv {
		display: grid;
		grid-template-columns: max-content 1fr;
		gap: 0.3rem 0.9rem;
		margin: 0;
	}
	.kv dt {
		color: var(--text-dim);
		font-size: var(--fs-sm);
	}
	.kv dd {
		margin: 0;
		min-width: 0;
		overflow-wrap: anywhere;
		/* Match the label: a value set larger than its own dt reads as a heading
		   for the row below it. */
		font-size: var(--fs-sm);
	}
	/* A model reads as "the name you recognise" first, with the configured spec
	   after it for the times you need to copy or compare the real thing. */
	.models {
		list-style: none;
		margin: 0;
		padding: 0;
		display: flex;
		flex-direction: column;
		gap: 0.15rem;
	}
	.label {
		margin-right: 0.5rem;
	}
	.spec {
		color: var(--text-dim);
	}
	.path {
		display: inline-flex;
		align-items: center;
		gap: 0.4rem;
	}
	.tester {
		display: flex;
		gap: 0.5rem;
		margin-top: 0.3rem;
	}
	.tester input {
		flex: 1;
	}
	.tester button {
		flex-shrink: 0;
	}
	.result {
		margin: 0.6rem 0 0;
	}
	.result.ok {
		color: var(--ok);
	}
	.result.bad {
		color: var(--err);
	}

	@media (max-width: 640px) {
		.about {
			padding: 0;
			gap: var(--sp-4);
		}
		h3 {
			margin-bottom: var(--sp-2);
			font-size: var(--fs-md);
			font-weight: 600;
		}
		.kv {
			gap: var(--sp-2) var(--sp-3);
		}
		/* Copy: 28px visible, 44px hit area (the padding holds the overlay). */
		.path {
			padding-right: var(--sp-2);
		}
		.path :global(.copy) {
			position: relative;
			justify-content: center;
			flex-shrink: 0;
			width: 28px;
			min-height: 28px;
			margin-block: -4px;
		}
		.path :global(.copy)::after {
			content: '';
			position: absolute;
			inset: -8px;
		}
	}
</style>
