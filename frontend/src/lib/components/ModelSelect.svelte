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
	import { onMount } from 'svelte';
	import { api } from '#lib/api.ts';
	import type { ModelEntry, ModelMenu } from '#lib/types.ts';
	import { cachedModelMenu, loadModelMenu } from '#lib/modelMenu.ts';
	import { viewport } from '#lib/viewport.svelte.ts';
	import { closeOnBack } from '#lib/pickerSheet.svelte.ts';
	import { CubeIcon, CaretDownIcon, PlusIcon, MinusIcon } from 'phosphor-svelte';

	let {
		value = $bindable(''),
		onpick,
		name = 'Agent model',
		defaultLabel,
		placement = 'up'
	}: {
		value?: string;
		onpick?: () => void;
		name?: string; // what is being picked (the trigger's title and accessible name)
		// Offer "Default" (value ""), naming what it stands for (a spec on the
		// menu shows as its label). The value is then never replaced by the
		// menu's default, and one not on the menu stays choosable.
		defaultLabel?: string;
		// Which way the menu opens: up, or toward the side with more room.
		placement?: 'up' | 'auto';
	} = $props();

	// Seed synchronously from the prefetched cache (common case) so the pill shows
	// its model immediately rather than populating after the fetch resolves.
	const cached = cachedModelMenu();
	let models = $state<ModelEntry[]>(cached?.models ?? []);
	// Label of the current selection. Falls back to the raw spec when the menu
	// hasn't loaded yet, or when the run was started with a spec no longer listed
	// — the pill must never go blank just because we can't shorten it.
	const defaultText = $derived(
		defaultLabel === undefined ? '' : models.find((m) => m.spec === defaultLabel)?.label || defaultLabel
	);
	const selectedLabel = $derived(
		value === '' && defaultLabel !== undefined
			? `Default: ${defaultText}`
			: models.find((m) => m.spec === value)?.label || value
	);
	const offMenu = $derived(defaultLabel !== undefined && value !== '' && !models.some((m) => m.spec === value));
	let open = $state(false);
	let down = $state(false);
	let adding = $state(false);
	let newSpec = $state('');
	let error = $state('');

	if (cached) applyMenu(cached);

	function applyMenu(menu: ModelMenu, preferred?: string) {
		models = menu.models;
		const specs = models.map((m) => m.spec);
		if (preferred && specs.includes(preferred)) value = preferred;
		else if (defaultLabel === undefined && (!value || !specs.includes(value))) value = menu.default || specs[0] || '';
	}

	function focusEl(node: HTMLInputElement) {
		node.focus();
	}

	closeOnBack(
		() => open,
		() => done()
	);

	// Close and hand focus back to the trigger: the menu's focused control is
	// about to unmount, and losing focus would fold the host form.
	let triggerEl = $state<HTMLButtonElement>();
	function done() {
		triggerEl?.focus();
		open = false;
	}

	// Escape closes the menu, and only the menu (not a host sheet around it).
	function onWrapKey(e: KeyboardEvent) {
		if (e.key !== 'Escape' || !open) return;
		e.preventDefault();
		done();
	}

	// Close the popover on any click outside it.
	function clickOutside(node: HTMLElement, cb: () => void) {
		function handle(e: MouseEvent) {
			if (!node.contains(e.target as Node)) cb();
		}
		document.addEventListener('click', handle, true);
		return {
			destroy() {
				document.removeEventListener('click', handle, true);
			}
		};
	}

	// load fills the menu from the cache; force refetches (after add/remove).
	async function load(preferred?: string, force = false) {
		try {
			applyMenu(await loadModelMenu(force), preferred);
			error = '';
		} catch (e) {
			error = String(e);
		}
	}

	// Cache miss (expanded before the prefetch resolved): fetch on mount.
	onMount(() => {
		if (!cached) load();
	});

	// The room the menu has on its side (desktop), in px: it scrolls within it
	// rather than run off the viewport, wherever the picker sits (a popover).
	let room = $state(0);
	function toggle() {
		if (!open && triggerEl && !viewport.isPhone) {
			const r = triggerEl.getBoundingClientRect();
			if (placement === 'auto') down = r.top < window.innerHeight - r.bottom;
			room = Math.max(120, (down ? window.innerHeight - r.bottom : r.top) - 12);
		}
		open = !open;
	}

	function select(spec: string) {
		value = spec;
		// The parent may restore focus (e.g. back to the composer); else the
		// trigger keeps it, as the picked row unmounts.
		if (onpick) {
			open = false;
			onpick();
		} else done();
	}

	async function add() {
		const spec = newSpec.trim();
		if (!spec) return;
		try {
			await api.addModel(spec);
			newSpec = '';
			adding = false;
			await load(spec, true); // force: the menu changed
		} catch (e) {
			error = String(e);
		}
	}

	// keepFocus stops a menu button from TAKING focus on mousedown (the click
	// still fires). Without it, add/remove destroy the very button that was
	// clicked, the browser then moves focus to <body> and fires focusout with a
	// null relatedTarget, and StartRunForm reads that as "focus left the form" —
	// so removing a model collapsed the whole composer out from under the menu.
	// The parent's own guard hides it intermittently: typing in the "add model"
	// input marks the form dirty, and a dirty form stays expanded, which is why
	// the collapse looked random.
	function keepFocus(e: MouseEvent) {
		e.preventDefault();
	}

	async function remove(e: Event, spec: string) {
		e.stopPropagation();
		try {
			await api.removeModel(spec);
			await load(undefined, true); // force: the menu changed
		} catch (err) {
			error = String(err);
		}
	}
</script>

<div class="wrap" use:clickOutside={() => (open = false)} onkeydown={onWrapKey} role="presentation">
	<button
		type="button"
		bind:this={triggerEl}
		class="trigger"
		title={value ? `${name}\n${value}` : name}
		aria-label="{name}: {selectedLabel || 'select model'}"
		aria-expanded={open}
		onclick={toggle}
	>
		<CubeIcon size={16} />
		<span class="label">{selectedLabel || 'select model'}</span>
		<span class="caret"><CaretDownIcon size={12} /></span>
	</button>
	{#if open}
		<div class="menu" class:down style:max-height={room && !viewport.isPhone ? `min(65dvh, ${room}px)` : undefined}>
			{#if viewport.isPhone}
				<!-- Phone: the menu is a bottom sheet; this is its header. -->
				<div class="sheet-head"><span>{name}</span><button type="button" class="done" onclick={done}>Done</button></div>
			{/if}
			{#if defaultLabel !== undefined}
				<div class="row" class:selected={value === ''}>
					<button type="button" class="pick" onclick={() => select('')}>
						<span class="pick-label">Default</span>
						<span class="pick-spec">{defaultText}</span>
					</button>
				</div>
				{#if offMenu}
					<div class="row selected">
						<button type="button" class="pick" onclick={() => select(value)}>
							<span class="pick-label">{value}</span>
							<span class="pick-spec">not on the menu</span>
						</button>
					</div>
				{/if}
			{/if}
			{#each models as m (m.spec)}
				<div class="row" class:selected={m.spec === value}>
					<!-- Two lines rather than a tooltip: the spec is what you are actually
					     choosing, so it stays legible at the moment of choosing. The label
					     is lossy and may be flat wrong for an unusual spec. -->
					<button type="button" class="pick" onclick={() => select(m.spec)}>
						<span class="pick-label">
							{m.label || m.spec}
							{#if m.duplicate}
								<span
									class="dup"
									title="Another entry has the same provider spec, differing only by its #nickname. Both start identical runs, but they will be labelled differently everywhere."
									>duplicate</span
								>
							{/if}
						</span>
						{#if m.label && m.label !== m.spec}
							<span class="pick-spec">{m.spec}</span>
						{/if}
					</button>
					{#if m.removable}
						<button
							type="button"
							class="rm"
							title="Remove"
							aria-label="Remove model"
							onmousedown={keepFocus}
							onclick={(e) => remove(e, m.spec)}
						>
							<MinusIcon size={14} />
						</button>
					{/if}
				</div>
			{/each}
			{#if adding}
				<div class="row">
					<input
						class="newspec"
						bind:value={newSpec}
						use:focusEl
						placeholder="vertex:model-id"
						onkeydown={(e) => {
							if (e.key === 'Enter') {
								// Not the host form's Enter (submitting it, or a run).
								e.preventDefault();
								e.stopPropagation();
								add();
							} else if (e.key === 'Escape') {
								e.stopPropagation();
								adding = false;
							}
						}}
					/>
					<button type="button" class="ok" onmousedown={keepFocus} onclick={add}>add</button>
				</div>
			{:else}
				<button
					type="button"
					class="addrow"
					onmousedown={keepFocus}
					onclick={() => (adding = true)}
				>
					<PlusIcon size={13} /> Add model…
				</button>
			{/if}
			{#if error}<p class="err">{error}</p>{/if}
		</div>
	{/if}
</div>

<style>
	.wrap {
		position: relative;
	}
	.trigger {
		display: inline-flex;
		align-items: center;
		gap: 0.35rem;
		height: 2rem;
		background: var(--bg-elev);
		border: 1px solid var(--border);
		color: var(--text);
		border-radius: var(--radius-sm);
		padding: 0 0.55rem;
		cursor: pointer;
		font-size: var(--fs-sm);
	}
	.label {
		overflow: hidden;
		text-overflow: ellipsis;
		white-space: nowrap;
		max-width: 190px;
	}
	.caret {
		display: inline-flex;
		color: var(--text-dim);
	}
	.menu {
		position: absolute;
		bottom: calc(100% + 4px);
		left: 0;
		/* Floor, not a fit: short labels ("opus-5") would otherwise collapse the
		   menu to a sliver, and the rows below carry a dimmed second line that
		   reads badly in a narrow column. */
		min-width: 300px;
		/* Cap horizontal growth so a long custom spec (e.g. with several query
		   params) wraps inside the menu rather than pushing the trailing
		   remove button past the viewport edge (where it can't be clicked).
		   28rem fits ~50 chars of typical model spec on one line. */
		max-width: 28rem;
		/* Safety guard, not a fit. The menu opens UPWARD, so what actually bounds
		   it is the gap between the trigger and the top of the viewport — which CSS
		   can't see. 65dvh approximates that generously: it leaves a normal menu
		   alone and only engages when the list would otherwise run off-screen,
		   where the top entries would be unreachable rather than merely clipped. */
		max-height: 65dvh;
		overflow-y: auto;
		overscroll-behavior: contain; /* don't chain the scroll to the page behind */
		background: var(--bg-elev2);
		border: 1px solid var(--border);
		border-radius: var(--radius-md);
		padding: 0.25rem;
		z-index: 10;
		box-shadow: 0 8px 24px rgba(0, 0, 0, 0.4);
	}
	.menu.down {
		bottom: auto;
		top: calc(100% + 4px);
	}
	.row {
		display: flex;
		/* start (not center) so the remove button sits beside the FIRST line
		   of a wrapped spec, rather than mid-block of a 3-line entry. */
		align-items: start;
		gap: 0.25rem;
	}
	.row.selected {
		background: color-mix(in srgb, var(--accent) 12%, transparent);
		border-radius: var(--radius-xs);
	}
	.pick {
		flex: 1;
		min-width: 0; /* allow shrink-to-fit so the row can constrain the .pick width */
		text-align: left;
		background: none;
		border: none;
		color: var(--text);
		padding: 0.4rem 0.5rem;
		cursor: pointer;
		font: inherit;
		/* Plain fill-each-line wrap. Model specs are URL-shaped
		   (vertex:claude-…?thinking=true&max_tokens=8192), and with
		   overflow-wrap: anywhere the browser still tries to find "word"
		   boundaries first (after & or =) and ends up with ragged short
		   lines and orphans. word-break: break-all just fills each line to
		   the edge and continues — much cleaner for opaque identifier-like
		   strings with no real prose structure. */
		word-break: break-all;
	}
	.pick:hover {
		color: var(--accent);
	}
	.pick-label {
		display: block;
	}
	/* The full spec, dimmed and smaller: present for verification, not competing
	   with the label for attention. Inherits the .pick word-break so a long spec
	   still fills each line rather than orphaning fragments. */
	.pick-spec {
		display: block;
		font-size: 0.78em;
		color: var(--text-dim);
		margin-top: 0.1rem;
	}
	/* Informational, not alarming: two entries for one endpoint is how a relabel
	   looks mid-flight, so this is a nudge to tidy up, not an error. */
	.dup {
		margin-left: 0.35rem;
		font-size: 0.7em;
		text-transform: uppercase;
		letter-spacing: 0.03em;
		color: var(--warn, var(--text-dim));
		border: 1px solid currentColor;
		border-radius: var(--radius-xs);
		padding: 0 0.25rem;
		vertical-align: 0.1em;
	}
	.rm,
	.ok {
		display: inline-flex;
		align-items: center;
		background: none;
		border: none;
		color: var(--text-dim);
		cursor: pointer;
		padding: 0.4rem 0.5rem;
		font: inherit;
	}
	.rm:hover {
		color: var(--err);
	}
	.addrow {
		display: flex;
		align-items: center;
		gap: 0.4rem;
		width: 100%;
		background: none;
		border: none;
		border-top: 1px solid var(--border);
		margin-top: 0.25rem;
		color: var(--text-dim);
		padding: 0.45rem 0.5rem;
		cursor: pointer;
		font: inherit;
	}
	.addrow:hover {
		color: var(--text);
	}
	.newspec {
		flex: 1;
		font: inherit;
	}
	.err {
		font-size: var(--fs-sm);
		margin: 0.25rem 0.5rem 0;
	}


	@media (max-width: 640px) {
		.label {
			flex: 1;
			max-width: none;
			text-align: left;
		}
		.pick-spec,
		.dup {
			font-size: var(--fs-xs);
		}
		/* The menu is a bottom sheet over a scrim wherever the picker sits (in a
		   form inside a scrolling sheet, an absolute menu would be clipped);
		   StartRunForm gives its footer's other pickers the same sheet. The
		   trigger's ::after catches a tap on the scrim, so the tap closes the
		   menu (the trigger toggles it) instead of reaching what's underneath. */
		.menu {
			position: fixed;
			z-index: 32;
			inset: auto 0 calc(100dvh - var(--app-h, 100dvh)) 0;
			min-width: 0;
			max-width: none;
			max-height: calc(var(--app-h, 100dvh) * 0.7);
			padding: 0 var(--sheet-pad-x, var(--sp-2)) var(--sp-3);
			background: var(--bg-elev);
			border-bottom: none;
			border-radius: var(--sheet-radius) var(--sheet-radius) 0 0;
			box-shadow: 0 0 0 100vmax var(--scrim);
		}
		.sheet-head {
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
		.sheet-head::before {
			content: '';
			position: absolute;
			top: var(--sp-2);
			left: calc(50% - 16px);
			width: 32px;
			height: 4px;
			border-radius: 2px;
			background: var(--border);
		}
		.sheet-head > .done {
			padding: 0 var(--sp-3);
			background: none;
			border: none;
			color: var(--accent);
			font-weight: 600;
		}
		.wrap:has(> .menu) > .trigger::after {
			content: '';
			position: fixed;
			inset: 0;
			z-index: 31;
		}
	}
</style>
