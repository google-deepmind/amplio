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
	import type { SessionDTO } from '#lib/types.ts';
	import { timeAgo, formatLocale } from '#lib/time.ts';
	import StatusBadge from './StatusBadge.svelte';
	import SessionStateIcons from './SessionStateIcons.svelte';
	import {
		AndroidLogoIcon,
		CaretDownIcon,
		ChatTeardropIcon,
		CubeIcon,
		LinkIcon,
		PathIcon
	} from 'phosphor-svelte';
	import { iconForName } from '#lib/sessionIcon.ts';
	import { viewport } from '#lib/viewport.svelte.ts';

	// One row per session, echoing the run card's visual language (identity icon
	// · name · task fade · workspace chip · status · step+time). The name is the
	// session_id (a human nickname). Rows are links to each session's trajectory
	// so they're bookmarkable / middle-clickable; the parent/child tree is shown
	// by indentation. No overflow menu. At a row's end, beside its link, the
	// session's state while active (SessionStateIcons: verification, loops),
	// each a link of its own to the Inspector.
	//
	// Two densities, same markup:
	//   - "card"     (default): the Overview's list — each row a bordered card with
	//                the task snippet, workspace chip and step·time meta.
	//   - "selector": picker duty inside the log viewer — no card chrome, tighter
	//                rows, meta dropped to `title=`, and the current row lit. Only
	//                the identity of the session matters there, so ~40% shorter.
	//
	// hrefFor lets the caller re-target the rows (the viewer points them at
	// itself, preserving the current mode); the default is the trajectory view.
	let {
		runId,
		sessions,
		variant = 'card',
		selectedId = '',
		hrefFor
	}: {
		runId: string;
		sessions: SessionDTO[];
		variant?: 'card' | 'selector';
		selectedId?: string;
		hrefFor?: (s: SessionDTO) => string;
	} = $props();

	const compact = $derived(variant === 'selector');
	const linkFor = $derived(
		hrefFor ?? ((s: SessionDTO) => `/runs/${runId}/sessions/${s.session_id}`)
	);

	const roots = $derived(sessions.filter((s) => !s.parent_id));
	function childrenOf(id: string) {
		return sessions.filter((s) => s.parent_id === id);
	}

	// Show a session's workspace chip only when it DIVERGES from where it would
	// inherit — i.e. its parent session's workspace (compared on the full,
	// already-resolved path). This is per-parent, not per-root, so it handles
	// chains: a linked sub-agent A shows a chip; A's inherit-mode child B does
	// not (B's workspace equals A's), even though both differ from the root. A
	// root session inherits the run's workspace (shown in the run header), so it
	// never shows a chip.
	// Phone, card variant: a big tree would push everything after it screens
	// down, so show the first rows in tree order and let "All N sessions"
	// expand the rest in place (the session view's selector does the same).
	// A prefix of the depth-first order always includes each row's ancestors.
	const COLLAPSED_ROWS = 5;
	const collapsible = $derived(
		viewport.isPhone && !compact && sessions.length > COLLAPSED_ROWS + 1
	);
	let showAll = $state(false);
	const shownIds = $derived.by(() => {
		const order: string[] = [];
		const walk = (s: SessionDTO) => {
			order.push(s.session_id);
			childrenOf(s.session_id).forEach(walk);
		};
		roots.forEach(walk);
		return new Set(order.slice(0, COLLAPSED_ROWS));
	});
	const hidden = (s: SessionDTO) => collapsible && !showAll && !shownIds.has(s.session_id);

	const wsById = $derived(new Map(sessions.map((s) => [s.session_id, s.workspace ?? ''])));
	function ownsWorkspace(s: SessionDTO): boolean {
		const ws = s.workspace ?? '';
		if (!ws || !s.parent_id) return false;
		return ws !== (wsById.get(s.parent_id) ?? '');
	}

	// The model chip follows the same rule: shown where a sub-agent's model
	// diverges from its parent's, i.e. where a model was asked for at spawn. Its
	// descendants inherit it and show none. llm is the EFFECTIVE model (the run's
	// when the session has none of its own), so a root never shows one.
	const llmById = $derived(new Map(sessions.map((s) => [s.session_id, s.llm ?? ''])));
	function ownsModel(s: SessionDTO): boolean {
		const m = s.llm ?? '';
		if (!m || !s.parent_id) return false;
		return m !== (llmById.get(s.parent_id) ?? '');
	}
</script>

{#snippet node(s: SessionDTO)}
	{@const AnimalIcon = iconForName(s.session_id)}
	<div class="node" class:hidden={hidden(s)}>
		<div class="sess-row" class:card={!compact} class:compact class:selected={s.session_id === selectedId}>
			<a
				class="sess"
				aria-current={s.session_id === selectedId ? 'true' : undefined}
				href={linkFor(s)}
				title={compact ? `${s.agent_type} · step ${s.current_step} · ${s.task ?? ''}` : undefined}
			>
				<span class="titleblock">
					<span class="identity" class:animal={AnimalIcon} title={s.agent_type}>
						{#if AnimalIcon}
							<AnimalIcon size={14} weight="bold" />
						{:else if s.agent_type === 'chatbot'}
							<ChatTeardropIcon size={14} weight="bold" />
						{:else}
							<AndroidLogoIcon size={14} weight="bold" />
						{/if}
					</span>
					<span class="name mono">{s.session_id}</span>
					{#if s.task && !compact}<span class="task" title={s.task}>{s.task}</span>{/if}
				</span>
				{#if ownsWorkspace(s) && !compact}
					<!-- LinkIcon (chain) instead of FolderIcon: the chip only shows
					     when this sub-agent's workspace DIVERGES from its parent's,
					     and the dominant cause is `WorkspaceMode = "link"` (linked
					     linked worktree on a shared repo). The chain conveys that
					     parent–child relationship; folder would just say "a
					     directory" without the linkage cue. -->
					<span class="chip" title={s.workspace}>
						<LinkIcon size={12} weight="bold" />
						<span class="chip-text">{s.workspace_name}</span>
					</span>
				{/if}
				{#if ownsModel(s) && !compact}
					<!-- CubeIcon and short label as on the run card; full spec in the
					     tooltip. -->
					<span class="chip" title="Model: {s.llm}">
						<CubeIcon size={12} weight="bold" />
						<span class="chip-text">{s.llm_name || s.llm}</span>
					</span>
				{/if}
				<StatusBadge status={s.status} />
				<!-- Icon instead of the word "step", matching RunCard: the same value in the
				     same visual language. Both densities show it — the selector is a
				     full-width strip, so the three characters fit there too — but only the
				     card variant has room for the relative time beside it. In the selector
				     the row's own title already spells out "step N", so the span doesn't
				     repeat it. -->
				<span
					class="meta dim"
					title={compact
						? undefined
						: `step ${s.current_step} · ${formatLocale(s.status_changed_at)}`}
				>
					<PathIcon size={12} weight="bold" />
					{s.current_step}{#if !compact}
						· {timeAgo(s.status_changed_at)}
					{/if}
				</span>
			</a>
			<SessionStateIcons {runId} session={s} />
		</div>
		{#each childrenOf(s.session_id) as c (c.session_id)}
			<div class="child">{@render node(c)}</div>
		{/each}
	</div>
{/snippet}

{#each roots as r (r.session_id)}
	{@render node(r)}
{/each}
{#if collapsible}
	<button type="button" class="more" aria-expanded={showAll} onclick={() => (showAll = !showAll)}>
		{showAll ? 'Fewer sessions' : `All ${sessions.length} sessions`}
		<CaretDownIcon size={12} weight="bold" />
	</button>
{/if}

<style>
	/* The row carries the chrome (bg/border/radius from .card), its link the
	   padding, so the whole row but the state icons is the link; row density
	   matches RunCard. */
	.sess-row {
		display: flex;
		align-items: center;
		margin-bottom: 0.35rem;
	}
	.sess-row.card {
		padding: 0;
	}
	.sess-row.card:hover {
		border-color: var(--accent-dim);
	}
	.sess-row > :global(.icons) {
		margin-right: 0.6rem;
	}
	.sess {
		flex: 1;
		min-width: 0;
		display: flex;
		align-items: center;
		gap: 0.7rem;
		padding: 0.5rem 0.9rem;
		color: var(--text);
	}
	.sess-row:has(> :global(.icons)) > .sess {
		padding-right: 0.4rem;
	}
	.sess:hover {
		text-decoration: none;
	}
	.sess:hover .name {
		color: var(--accent);
	}
	/* Selector density: the row is a picker entry, not a card. No border, no fill,
	   tighter padding. Selection is a soft accent WASH plus an accent name —
	   deliberately NOT the accent left-bar used by the phase index next to it:
	   one marker style per screen, or the eye stops reading it as a marker. */
	.sess-row.compact {
		margin-bottom: 0.1rem;
		border-radius: var(--radius-sm);
	}
	.sess-row.compact > :global(.icons) {
		margin-right: 0.3rem;
	}
	.sess-row.compact .sess {
		padding: 0.2rem 0.5rem;
		gap: 0.5rem;
	}
	.sess-row.compact:hover {
		background: var(--bg-elev2);
	}
	.sess-row.compact.selected {
		background: color-mix(in srgb, var(--accent) 12%, transparent);
	}
	.sess-row.compact.selected .name {
		color: var(--accent);
	}
	/* identity icon + name + task fade; consumes the space left of the chips. */
	.titleblock {
		flex: 1;
		min-width: 0;
		display: flex;
		align-items: center;
		gap: 0.6rem;
		overflow: hidden;
	}
	.identity {
		flex-shrink: 0;
		color: var(--text-dim);
		display: inline-flex;
		align-items: center;
	}
	/* When the noun maps to an animal (e.g. "swift-fox" → Dog), the animal
	   replaces the generic agent-type icon. Brighter than the fallback
	   chat/android marker so the row reads as a specific session at a
	   glance; type info still surfaces via the wrapper's title= on hover. */
	.identity.animal {
		color: var(--text);
	}
	.name {
		flex-shrink: 0;
		font-size: var(--fs-md);
		font-weight: 500;
		overflow: hidden;
		text-overflow: ellipsis;
		white-space: nowrap;
	}
	/* Task snippet — muted, single line, fading into transparency on the right
	   so it flows into the chips instead of slamming into them (mirrors RunCard). */
	.task {
		flex: 1 1 0;
		min-width: 0;
		font-size: var(--fs-sm);
		color: var(--text-dim);
		overflow: hidden;
		white-space: nowrap;
		mask-image: linear-gradient(to right, black calc(100% - 2rem), transparent);
		-webkit-mask-image: linear-gradient(to right, black calc(100% - 2rem), transparent);
	}
	.chip {
		flex-shrink: 0;
		display: inline-flex;
		align-items: center;
		gap: 0.3rem;
		font-family: var(--mono);
		font-size: var(--fs-xs);
		padding: 0.15rem 0.5rem;
		border: 1px solid var(--border);
		border-radius: var(--radius-pill);
		color: var(--text-dim);
		white-space: nowrap;
		max-width: 14rem;
	}
	.chip > :global(svg) {
		flex-shrink: 0;
	}
	.chip-text {
		overflow: hidden;
		text-overflow: ellipsis;
		min-width: 0;
	}
	.meta {
		flex-shrink: 0;
		font-size: var(--fs-sm);
		font-family: var(--mono);
		white-space: nowrap;
	}
	/* Nudge the step icon onto the text baseline (.meta is inline text, not a
	   flex row). :global() because the <svg> comes from phosphor-svelte. */
	.meta > :global(svg) {
		vertical-align: -0.15em;
	}
	/* Sub-agent nesting: indent + a connector rail, as before. */
	.child {
		margin-left: 1rem;
		padding-left: 0.5rem;
		border-left: 1px solid var(--border);
	}

	/* Phone. Card rows: icon, name and status on line 1; task, workspace chip
	   and step·time on line 2. Names ellipsise instead of widening the page. */
	@media (max-width: 640px) {
		.name {
			flex-shrink: 1;
			min-width: 0;
		}
		.sess-row.card {
			margin-bottom: var(--stack-gap);
		}
		.sess-row.card .sess {
			flex-wrap: wrap;
			gap: 0 var(--sp-2);
			padding: var(--card-pad-y) var(--card-pad-x);
		}
		.sess-row.card:has(> :global(.icons)) > .sess {
			padding-right: var(--sp-1);
		}
		.sess-row.card > :global(.icons) {
			margin-right: var(--sp-1);
		}
		.sess-row.card .titleblock {
			display: contents;
		}
		.sess-row.card .name {
			flex: 1 1 0;
		}
		/* Full-width break between the two lines. */
		.sess-row.card .sess::after {
			content: '';
			order: 1;
			flex-basis: 100%;
			height: var(--sp-1);
		}
		.sess-row.card .task {
			order: 2;
			text-overflow: ellipsis;
			mask-image: none;
			-webkit-mask-image: none;
		}
		.sess-row.card .chip {
			order: 3;
			flex-shrink: 1;
			min-width: 0;
			max-width: 40%;
		}
		.sess-row.card .meta {
			order: 4;
			margin-left: auto;
		}
		.sess-row.compact {
			height: var(--row-h);
			margin-bottom: 0;
		}
		.sess-row.compact .sess {
			align-self: stretch;
			padding: 0 var(--sp-3);
			gap: var(--sp-2);
		}
		.node.hidden {
			display: none;
		}
		.more {
			display: inline-flex;
			align-items: center;
			gap: var(--sp-1);
			position: relative;
			height: 30px;
			min-height: 0;
			padding: 0 var(--sp-3);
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
		/* One 12px step per level; right edges stay on the gutter. */
		.child {
			margin-left: var(--sp-1);
			padding-left: var(--sp-2);
		}
	}
</style>
