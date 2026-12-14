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
	// What this run's bash calls left running, grouped by the agent that started
	// them (or only one agent's, with `session`). Agents background servers,
	// watchers and test runs; this is where to see what survived. The inspector's
	// Processes section.
	//
	// POLLED, not pushed, and deliberately: the kernel has no event for an
	// arbitrary descendant forking or exiting, so this is a sample rather than a
	// stream. The page therefore shows the sample's age instead of implying it is
	// live, and stops polling when the tab is hidden — a scan costs real syscalls
	// and nobody should pay for a forgotten background tab.
	import { api, errorText } from '#lib/api.ts';
	import { auth } from '#lib/auth.svelte.ts';
	import { formatElapsed } from '#lib/time.ts';
	import { serverSettings } from '#lib/serverSettings.svelte.ts';
	import type { ProcessNode, ProcessSnapshot } from '#lib/types.ts';
	import { viewport } from '#lib/viewport.svelte.ts';
	import { SvelteSet } from 'svelte/reactivity';
	import {
		ArrowClockwiseIcon,
		CaretDownIcon,
		ClockIcon,
		CpuIcon,
		HashIcon,
		MemoryIcon,
		WarningIcon
	} from 'phosphor-svelte';

	// 5s, not 1-2s: a process list changes on human timescales, the scan costs
	// real syscalls, and Refresh covers "I want it now". The age beside the
	// heading ticks every second, so a slower cadence still reads as alive
	// rather than frozen.
	const POLL_MS = 5000;

	let { runId, session = '' }: { runId: string; session?: string } = $props();

	let snap = $state<ProcessSnapshot | null>(null);
	let error = $state('');
	// Only a CLICK disables the button. Reflecting background polls there made it
	// flicker once per tick, which reads as a glitch rather than as feedback.
	let refreshing = $state(false);
	let now = $state(serverSettings.now()); // 1s ticker, so the sample age counts up between polls
	let timer: ReturnType<typeof setTimeout> | null = null;

	async function load(manual = false) {
		if (!runId || !auth.authed) return; // token-gated: command lines carry secrets
		if (manual) refreshing = true;
		try {
			snap = await api.getProcesses(runId);
			error = '';
			now = serverSettings.now();
		} catch (e) {
			error = errorText(e);
		} finally {
			if (manual) refreshing = false;
		}
	}

	// One timer, rescheduled after each response rather than a fixed interval, so
	// a slow scan can never stack requests on top of each other. A chain whose
	// list went away (or moved to another run) during its poll ends there.
	let chain = 0;
	function schedule(mine: number) {
		if (mine !== chain) return;
		if (timer) clearTimeout(timer);
		timer = setTimeout(async () => {
			if (!document.hidden && snap?.supported !== false) await load();
			schedule(mine);
		}, POLL_MS);
	}

	$effect(() => {
		const id = runId;
		if (!id) return;
		load();
		schedule(++chain);
		const onVisible = () => {
			if (!document.hidden) load(); // catch up the moment the tab comes back
		};
		document.addEventListener('visibilitychange', onVisible);
		const tick = setInterval(() => {
			if (!document.hidden) now = serverSettings.now();
		}, 1000);
		return () => {
			chain++;
			document.removeEventListener('visibilitychange', onVisible);
			clearInterval(tick);
			if (timer) clearTimeout(timer);
			timer = null;
		};
	});

	// Grouped by the agent that started them. A process knows its own session
	// because the bash tool exports it into the environment, so this works even
	// for something whose launching shell died hours ago.
	type Group = { session: string; roots: ProcessNode[]; count: number };
	const groups = $derived.by<Group[]>(() => {
		const by = new Map<string, ProcessNode[]>();
		for (const r of snap?.roots ?? []) {
			if (session && r.session_id !== session) continue;
			const k = r.session_id || '(unknown session)';
			const list = by.get(k);
			if (list) list.push(r);
			else by.set(k, [r]);
		}
		return [...by.entries()]
			.map(([session, roots]) => ({ session, roots, count: roots.reduce(countTree, 0) }))
			.sort((a, b) => a.session.localeCompare(b.session));
	});
	function countTree(acc: number, p: ProcessNode): number {
		return acc + 1 + (p.children ?? []).reduce(countTree, 0);
	}
	const shown = $derived(groups.reduce((n, g) => n + g.count, 0));


	function fmtBytes(n: number): string {
		if (n >= 1 << 30) return `${(n / (1 << 30)).toFixed(1)}G`;
		if (n >= 1 << 20) return `${Math.round(n / (1 << 20))}M`;
		return `${Math.round(n / 1024)}K`;
	}
	// CPU time keeps one decimal under 10s: the difference between 0.0s and 0.4s
	// is the difference between "asleep" and "doing something", and rounding to
	// a whole second erases it.
	function fmtCPU(ms: number): string {
		const sec = ms / 1000;
		return sec < 10 ? `${sec.toFixed(1)}s` : fmtDuration(sec);
	}
	function fmtDuration(sec: number): string {
		if (sec < 60) return `${Math.round(sec)}s`;
		if (sec < 3600) return `${Math.floor(sec / 60)}m${String(Math.round(sec % 60)).padStart(2, '0')}s`;
		const h = Math.floor(sec / 3600);
		return `${h}h${String(Math.floor((sec % 3600) / 60)).padStart(2, '0')}m`;
	}
	// Phone only: the command is clamped to three lines and touch cannot show
	// the title tooltip, so a clamped command gets a toggle to show all of it.
	const clamped = new SvelteSet<number>();
	const expanded = new SvelteSet<number>();
	function watchClamp(node: HTMLElement, pid: number) {
		const ro = new ResizeObserver(() => {
			if (node.scrollHeight > node.clientHeight + 1) clamped.add(pid);
			else if (!expanded.has(pid)) clamped.delete(pid);
		});
		ro.observe(node);
		return {
			destroy() {
				ro.disconnect();
				clamped.delete(pid);
				expanded.delete(pid);
			}
		};
	}
	function toggle(pid: number) {
		if (expanded.has(pid)) expanded.delete(pid);
		else expanded.add(pid);
	}

	// Only the states worth a second look get a word; S (sleeping) is the normal
	// resting state of nearly everything and labelling it would be noise.
	function stateLabel(s: string): string {
		return { Z: 'zombie', D: 'uninterruptible', T: 'stopped', R: 'running' }[s] ?? '';
	}
</script>

{#if auth.authed}
	<div class="head">
		{#if snap?.supported}
			<span class="dim small">
				{shown}
				{shown === 1 ? 'process' : 'processes'}{session ? ` of ${session}` : ''}
				{#if snap.total > 0}· sampled {formatElapsed(snap.taken_at, now)} ago in {snap.scan_millis}ms{/if}
			</span>
		{/if}
		<button class="refresh" onclick={() => load(true)} disabled={refreshing} title="Sample again now">
			<ArrowClockwiseIcon size={14} weight="bold" />
			Refresh
		</button>
	</div>
{/if}

{#if !auth.authed}
	<p class="dim small">Only the run's owner sees its processes: command lines can carry secrets.</p>
{:else if error}
	<p class="err">{error}</p>
{:else if snap && !snap.supported}
	<p class="dim">Process listing is not supported on {snap.platform}.</p>
{:else if !snap}
	<p class="dim small">Loading…</p>
{:else if shown === 0}
	<p class="dim">
		Nothing running{session ? ` for ${session}` : ''}. Processes appear here while an agent's bash
		call is working, and stay while anything it started outlives the call.
	</p>
{:else}
	{#each groups as g (g.session)}
		<section class="grp">
			<h3 class="grp-head mono">
				{g.session}
				<span class="dim small">{g.count}</span>
			</h3>
			{#each g.roots as r (r.pid)}
				{@render row(r, 0)}
			{/each}
		</section>
	{/each}
{/if}

{#snippet row(p: ProcessNode, depth: number)}
	{@const label = stateLabel(p.state)}
	<div class="proc" style="padding-left: {depth * 16}px">
		<span class="pid mono dim" title="Process id">
			<HashIcon size={11} weight="bold" />{p.pid}
		</span>
		{#if p.orphan}
			<!-- Its bash call has exited, so nothing will clean this up on timeout:
			     the case this page exists to surface. -->
			<span class="tag orphan" title="Reparented — the bash call that started it has exited">
				<WarningIcon size={11} weight="bold" /> orphan
			</span>
		{/if}
		{#if label && p.state !== 'R'}<span class="tag warn">{label}</span>{/if}
		<code
			class="cmd"
			class:open={expanded.has(p.pid)}
			id="cmd-{p.pid}"
			title={p.cmdline}
			use:watchClamp={p.pid}>{p.cmdline || '(no command line)'}</code
		>
		{#if viewport.isPhone && clamped.has(p.pid)}
			<button
				type="button"
				class="more"
				aria-expanded={expanded.has(p.pid)}
				aria-controls="cmd-{p.pid}"
				onclick={() => toggle(p.pid)}
			>
				{expanded.has(p.pid) ? 'Show less' : 'Show full command'}
				<CaretDownIcon size={12} weight="bold" />
			</button>
		{/if}
		<!-- Three numbers, two of them durations: without the icons "3h04m · 2m58s ·
		     412M" is unreadable. Elapsed beside CPU time is the useful pair — a
		     process whose CPU time tracks its age is spinning, one whose CPU time
		     is flat is just sitting there. No percentage: over hours the totals
		     say more than an instantaneous rate, and a rate would need a second
		     sample and a paragraph of caveats. -->
		<span class="metrics mono dim small">
			<span class="metric" title="Elapsed since it started">
				<ClockIcon size={11} weight="bold" />{fmtDuration(p.elapsed_seconds)}
			</span>
			<span class="metric" title="CPU time consumed (user + system)">
				<CpuIcon size={11} weight="bold" />{fmtCPU(p.cpu_millis)}
			</span>
			<span class="metric" title="Resident memory">
				<MemoryIcon size={11} weight="bold" />{fmtBytes(p.rss_bytes)}
			</span>
		</span>
	</div>
	{#each p.children ?? [] as c (c.pid)}
		{@render row(c, depth + 1)}
	{/each}
{/snippet}

<style>
	.head {
		display: flex;
		align-items: baseline;
		gap: 0.6rem;
	}
	.refresh {
		margin-left: auto;
		display: inline-flex;
		align-items: center;
		gap: 0.3rem;
		font-size: var(--fs-sm);
		padding: 0.25rem 0.6rem;
		border: 1px solid var(--border);
		border-radius: var(--radius-pill);
		background: transparent;
		color: var(--text-dim);
		cursor: pointer;
	}
	.refresh:hover:not(:disabled) {
		color: var(--text);
		background: var(--bg-elev2);
	}
	.grp {
		margin-bottom: 1.1rem;
	}
	.grp-head {
		display: flex;
		align-items: baseline;
		gap: 0.5rem;
		margin: 0 0 0.35rem;
		font-size: var(--fs-sm);
		font-weight: 500;
	}
	.proc {
		display: flex;
		align-items: center;
		gap: 0.5rem;
		padding: 0.25rem 0.5rem;
		border-radius: var(--radius-sm);
	}
	.proc:hover {
		background: var(--bg-elev2);
	}
	.pid {
		flex-shrink: 0;
		display: inline-flex;
		align-items: center;
		gap: 0.15rem;
		font-size: var(--fs-sm);
		min-width: 5.2rem;
	}
	.metric {
		display: inline-flex;
		align-items: center;
		gap: 0.2rem;
		min-width: 4.2rem; /* columns line up down the list instead of ragging */
		justify-content: flex-end;
	}
	.cmd {
		flex: 1 1 0;
		min-width: 0;
		overflow: hidden;
		white-space: nowrap;
		font-size: var(--fs-sm);
		mask-image: linear-gradient(to right, black calc(100% - 1.5rem), transparent);
		-webkit-mask-image: linear-gradient(to right, black calc(100% - 1.5rem), transparent);
	}
	.metrics {
		flex-shrink: 0;
		display: inline-flex;
		align-items: center;
		gap: 0.7rem;
	}
	.tag {
		flex-shrink: 0;
		display: inline-flex;
		align-items: center;
		gap: 0.2rem;
		font-size: var(--fs-xs);
		padding: 0.05rem 0.4rem;
		border-radius: var(--radius-pill);
		border: 1px solid var(--border);
		color: var(--text-dim);
	}
	.tag.orphan {
		color: var(--warn, #e0a030);
		border-color: currentColor;
	}
	.tag.warn {
		color: var(--err);
		border-color: currentColor;
	}
	.err {
		color: var(--err);
	}

	@media (max-width: 640px) {
		/* Title and Refresh on one row, the sample line under them. */
		.head {
			flex-wrap: wrap;
			align-items: center;
			row-gap: 0;
			margin-bottom: var(--sp-4);
		}
		.head > .small {
			order: 1;
			flex-basis: 100%;
		}
		/* A 30px pill with a 44px hit area, like the other secondary buttons. */
		.refresh {
			position: relative;
			z-index: 1; /* its overlay reaches over the sample line below */
			min-height: 30px;
			flex-shrink: 0;
		}
		.refresh::after {
			content: '';
			position: absolute;
			inset: -8px 0;
		}
		.grp {
			margin-bottom: var(--section-gap);
		}
		.grp-head {
			align-items: center;
			font-size: var(--fs-md);
			font-weight: 600;
			margin-bottom: var(--sp-2);
		}
		.grp-head .small {
			font-family: system-ui, sans-serif;
			font-size: var(--fs-xs);
			font-weight: 400;
			padding: 0 var(--sp-2);
			border: 1px solid var(--border);
			border-radius: var(--radius-pill);
		}
		/* The command line is what this page is for; on one 390px row it got 43px.
		   It takes the second line, full width, clamped to three lines (the one
		   list where wrapping beats ellipsis: the command is the content). */
		.proc {
			flex-wrap: wrap;
			row-gap: 2px;
			padding: var(--sp-2);
		}
		.proc + .proc {
			border-top: 1px solid color-mix(in srgb, var(--border) 60%, transparent);
		}
		.cmd {
			order: 1;
			flex-basis: 100%;
			white-space: normal;
			overflow-wrap: anywhere;
			display: -webkit-box;
			-webkit-line-clamp: 3;
			line-clamp: 3;
			-webkit-box-orient: vertical;
			mask-image: none;
			-webkit-mask-image: none;
		}
		.cmd.open {
			-webkit-line-clamp: unset;
			line-clamp: none;
		}
		.more {
			order: 2;
			display: inline-flex;
			align-items: center;
			gap: var(--sp-1);
			position: relative;
			height: 24px;
			min-height: 0;
			padding: 0;
			border: 0;
			background: none;
			color: var(--text-dim);
			font-size: var(--fs-sm);
		}
		.more[aria-expanded='true'] > :global(svg) {
			transform: rotate(180deg);
		}
		.more::after {
			content: '';
			position: absolute;
			inset: calc((100% - var(--tap)) / 2) 0;
		}
		/* Desktop's aligned columns cost 150px of a 390px row; on phone the
		   metrics share line one with the pid and ride its right edge. */
		.pid,
		.metric {
			min-width: 0;
		}
		.metrics {
			margin-left: auto;
			gap: var(--sp-2);
		}
	}
</style>
