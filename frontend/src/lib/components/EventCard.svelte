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
	import type { AgentEvent, StopNotice } from '#lib/types.ts';
	import { renderMarkdown } from '#lib/markdown.ts';
	import { blobUrl } from '#lib/api.ts';
	import { CaretRightIcon } from 'phosphor-svelte';
	import ToolCall from './ToolCall.svelte';
	import RefusalNotice from './Refusal.svelte';
	import StopNoticeView from './StopNotice.svelte';
	import VerdictBadge from './VerdictBadge.svelte';
	import { eachTickText } from '#lib/verifyText.ts';
	import { tickLabel } from '#lib/loopSchedule.ts';
	// results maps a tool_call_id to its ToolResultEvent. When provided (the
	// trajectory view), this event's tool_calls render as paired call+result
	// blocks via <ToolCall>; absent, tool_calls render call-only (legacy).
	// stopNotice (from the event's DTO) flags an abnormal stop; unknown, an event
	// of a type this server doesn't know (a newer amplio's), shown as stored.
	let {
		ev,
		step,
		runId = '',
		results = {},
		stopNotice = undefined,
		unknown = false
	}: {
		ev: AgentEvent;
		step: number;
		runId?: string;
		results?: Record<string, AgentEvent>;
		stopNotice?: StopNotice;
		unknown?: boolean;
	} = $props();
	// How a child_result note's kind reads (event.NoteLabel on the server).
	const noteLabels: Record<string, string> = {
		leftover: 'left running',
		verified: 'verified by',
		not_verified: 'not verified'
	};
	// One line for a change to the session's verification (a verifier's outcome
	// shows as its badge instead; a stale one's badge is followed by why it
	// was ignored).
	function verifyLine(e: AgentEvent): string {
		if (e.action === 'stale' && e.outcome) return `stale: verifier ${e.outcome.verifier}'s verdict, ignored · ${e.reason ?? ''}`;
		if (e.outcome) return `from verifier ${e.outcome.verifier}`;
		return [
			e.action,
			e.by && `by ${e.by}`,
			e.verifier && `verifier ${e.verifier}`,
			e.round && `round ${e.round}`,
			e.criteria && `against: ${e.criteria}`,
			e.action === 'withdrawn' && e.reason ? `${e.reason}: never delivered` : ''
		]
			.filter(Boolean)
			.join(' · ');
	}
	const loopVerbs: Record<string, string> = { set: 'set', edit: 'changed', stop: 'stopped', ended: 'ended' };
	// The header label: what wrote the event, when that isn't its type alone.
	const label = $derived(
		ev.type === 'user' && ev.check
			? `amplio · ${ev.check}`
			: ev.type === 'user' && ev.loop
				? tickLabel(ev.loop)
				: ev.type === 'loop'
					? `loop ${ev.id} · ${loopVerbs[ev.action ?? ''] ?? ev.action}${ev.by ? ` by ${ev.by}` : ''}`
					: ev.type
	);
	// A loop event has no content field; show what it changed.
	const loopBody = $derived(
		ev.type === 'loop'
			? [
					ev.schedule ? ev.schedule.spec : '',
					ev.prompt ? `prompt: ${ev.prompt}` : '',
					ev.verify ? eachTickText(ev.verify) : '',
					ev.reason ?? ''
				]
					.filter(Boolean)
					.join('\n')
			: ''
	);
</script>

<div class="evt {ev.type}" class:unknown>
	<div class="hd">
		<span class="type">{label}</span>
		<span class="dim">step {step}</span>
	</div>
	{#if unknown}
		<p class="newer dim small">Event from a newer amplio (type <code>{ev.type}</code>): not shown to the agent.</p>
		<details>
			<summary>
				<span class="caret"><CaretRightIcon size={12} /></span>
				<span class="dim">raw event</span>
			</summary>
			<pre class="pre">{JSON.stringify(ev, null, 2)}</pre>
		</details>
	{:else}
		{#if ev.thoughts}
			<details>
				<summary>
					<span class="caret"><CaretRightIcon size={12} /></span>
					<span class="dim">thinking</span>
				</summary>
				<div class="md dim">{@html renderMarkdown(ev.thoughts)}</div>
			</details>
		{/if}
		{#if ev.content}
			{#if ev.type === 'assistant'}
				<!-- Agent prose → markdown; tool results / inputs / system stay raw. -->
				<div class="md">{@html renderMarkdown(ev.content)}</div>
			{:else}
				<pre class="pre">{ev.content}</pre>
			{/if}
		{/if}
		{#if loopBody}
			<pre class="pre">{loopBody}</pre>
		{/if}
		{#if ev.refusal}
			<RefusalNotice refusal={ev.refusal} />
		{/if}
		{#if stopNotice}
			<StopNoticeView notice={stopNotice} />
		{/if}
		{#if ev.tool_calls?.length}
			{#each ev.tool_calls as tc (tc.id)}
				{@const res = results[tc.id]}
				<div class="toolwrap">
					<ToolCall
						name={tc.name}
						args={tc.arguments}
						result={res?.content}
						isError={res?.is_error ?? false}
						attachments={res?.attachments ?? []}
						outcome={res?.outcome}
						{runId}
					/>
				</div>
			{/each}
		{/if}
		{#if ev.attachments?.length}
			<div class="atts">
				{#each ev.attachments as att, i (att.blob_key ?? i)}
					{#if att.blob_key && att.mime_type.startsWith('image/')}
						<a
							class="att-img"
							href={blobUrl(runId, att.blob_key)}
							target="_blank"
							rel="noopener"
							title={att.source_hint}
						>
							<img src={blobUrl(runId, att.blob_key)} alt={att.source_hint ?? 'attachment'} />
						</a>
					{:else if att.blob_key}
						<a class="dim small" href={blobUrl(runId, att.blob_key)} target="_blank" rel="noopener">
							{att.source_hint ?? att.mime_type} ({att.size ?? 0} bytes)
						</a>
					{/if}
				{/each}
			</div>
		{/if}
		{#if ev.type === 'child_result'}
			<div class="dim small">
				child {ev.child_session_id} → {ev.verdict}{#if ev.leftover} · left running: {ev.leftover}{/if}{#each ev.notes ?? [] as n (n.kind + n.text)} · {noteLabels[n.kind] ?? n.kind}: {n.text}{/each}
			</div>
		{/if}
		{#if ev.type === 'verify'}
			<div class="dim small verify-line">
				{#if ev.outcome}<VerdictBadge outcome={ev.outcome} />{/if}{verifyLine(ev)}
			</div>
			{#if ev.outcome?.findings}
				<div class="md">{@html renderMarkdown(ev.outcome.findings)}</div>
			{/if}
		{:else if ev.outcome}
			<div class="verify-line"><VerdictBadge outcome={ev.outcome} /></div>
		{/if}
	{/if}
</div>

<style>
	.evt {
		border: 1px solid var(--border);
		border-left: 3px solid var(--border);
		border-radius: var(--radius-sm);
		padding: 0.5rem 0.7rem;
		background: var(--bg-elev);
	}
	.evt.assistant {
		border-left-color: var(--accent);
	}
	.evt.tool_result {
		border-left-color: var(--ok);
	}
	.evt.user {
		border-left-color: var(--warn);
	}
	.evt.child_result {
		border-left-color: var(--child);
	}
	.evt.unknown {
		border-left-style: dashed;
	}
	.evt.loop {
		border-left-color: var(--warn);
		border-left-style: dashed;
	}
	.newer {
		margin: 0 0 0.3rem;
	}
	.hd {
		display: flex;
		justify-content: space-between;
		font-size: var(--fs-sm);
		margin-bottom: 0.3rem;
	}
	.type {
		text-transform: uppercase;
		letter-spacing: 0.04em;
		color: var(--text-dim);
	}
	.accent {
		color: var(--accent);
	}
	.toolwrap {
		margin-top: 0.4rem;
	}
	.verify-line {
		display: flex;
		align-items: center;
		flex-wrap: wrap;
		gap: 0.35rem;
		margin-top: 0.2rem;
	}
	.atts {
		display: flex;
		flex-wrap: wrap;
		gap: 0.4rem;
		margin-top: 0.4rem;
	}
	.att-img img {
		max-width: min(16rem, 100%);
		max-height: 16rem;
		border: 1px solid var(--border);
		border-radius: var(--radius-sm);
		display: block;
	}
	.args {
		margin-top: 0.2rem;
		max-height: 22rem;
		overflow: auto;
	}
	details {
		margin-bottom: 0.3rem;
	}
	summary {
		cursor: pointer;
		display: flex;
		align-items: center;
		gap: 0.35rem;
		font-size: var(--fs-sm);
		list-style: none;
	}
	summary::-webkit-details-marker {
		display: none;
	}
	/* Disclosure caret (matches the trajectory view): rotates ▶ → ▼ on open. */
	.caret {
		display: inline-flex;
		flex-shrink: 0;
		color: var(--text-dim);
		transition: transform 0.12s ease;
	}
	details[open] > summary > .caret {
		transform: rotate(90deg);
	}
	summary:hover .caret {
		color: var(--text);
	}

	@media (max-width: 640px) {
		.evt {
			padding: var(--sp-2) var(--sp-3);
		}
		summary {
			position: relative;
		}
		summary::after {
			content: '';
			position: absolute;
			inset: calc((100% - var(--tap)) / 2) 0;
		}
	}
</style>
