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
	// One ```a2ui block in a chatbot reply, drawn as a form with the A2UI basic
	// catalog (@a2ui/lit's surface over @a2ui/web_core's v1.0 processor; see
	// lib/a2uiForms.ts for parsing, macros and the reply format). Its submit
	// sends the operator's reply; once answered — here, or by a reply already in
	// the transcript — the card is frozen showing what was chosen. A block that
	// doesn't parse or pass the allowlist says so in a line, with the block
	// itself folded away.
	import { onDestroy } from 'svelte';
	import { CheckCircleIcon } from 'phosphor-svelte';
	import { renderMarkdown } from '#lib/markdown.ts';
	import { parseForm, replyMessage, withoutUI, formText, OPEN, UI_KEY, type Form, type Reply } from '#lib/a2uiForms.ts';

	let {
		src,
		reply = null,
		onReply
	}: {
		src: string;
		// The operator's reply to this form, if the transcript has one.
		reply?: Reply | null;
		// Sends the reply; absent in the read-only log viewer (the form is shown
		// but can't be submitted).
		onReply?: (content: string) => Promise<void>;
	} = $props();

	let form = $state<Form | null>(null);
	let error = $state('');
	let sent = $state<Reply | null>(null); // submitted from this card, before the transcript catches up
	let sending = $state(false);
	let sendError = $state(''); // the last submit failed: why, shown next to the button
	let mounted = $state(false); // the renderer has drawn the form: Submit works from then on
	let host = $state<HTMLElement | null>(null);
	let processor: { model: { getSurface(id: string): any }; dispose?: () => void } | null = null;
	let subs: { unsubscribe(): void }[] = [];
	let splitter: MutationObserver | null = null;
	let card = $state<HTMLElement | null>(null);

	// The card grows after the chat has laid out (the renderer loads late, a
	// detail field opens): tell the page, which keeps a chat pinned to the
	// bottom there ("a2form-resize" bubbles from the card).
	$effect(() => {
		const el = card;
		if (!el) return;
		let h = 0;
		const ro = new ResizeObserver(() => {
			if (el.offsetHeight === h) return;
			h = el.offsetHeight;
			el.dispatchEvent(new CustomEvent('a2form-resize', { bubbles: true }));
		});
		ro.observe(el);
		return () => ro.disconnect();
	});

	// An option's description comes as the second line of its label (A2UI's
	// option label is one plain string). Show it as its own muted line: keep
	// the label in the text node Lit renders, and add the description after it
	// in a span of ours. Labels don't change once drawn, so Lit never writes
	// that text node again.
	function splitDescriptions(root: HTMLElement) {
		for (const el of root.querySelectorAll<HTMLElement>('.a2ui-option-text:not([data-a2form-split])')) {
			const node = [...el.childNodes].find((n) => n.nodeType === Node.TEXT_NODE && (n.textContent ?? '').includes('\n'));
			el.dataset.a2formSplit = '';
			if (!node) continue;
			const text = node.textContent ?? '';
			const i = text.indexOf('\n');
			node.textContent = text.slice(0, i);
			const desc = document.createElement('span');
			desc.className = 'a2form-desc';
			desc.textContent = text.slice(i + 1);
			el.append(desc);
		}
	}

	// A detail field shows while its "+ Add detail" toggle is on or it has
	// text; the macro bound the field's hidden flag to UI state kept in step.
	function syncToggle(surface: any, t: { open: string; text: string; flag: string }) {
		const open = surface.dataModel.get(t.open);
		const text = surface.dataModel.get(t.text);
		const shown = (Array.isArray(open) && open.includes(OPEN)) || (typeof text === 'string' && text.trim() !== '');
		if (surface.dataModel.get(t.flag) !== !shown) surface.dataModel.set(t.flag, !shown);
	}
	// restore shows an answer's values (a reply carries no UI state).
	function restore(surface: any, f: Form, dm: Record<string, unknown>) {
		// JSON copies: the form and a just-sent reply are Svelte state (proxies,
		// which structuredClone refuses).
		surface.dataModel.set('/', { ...withoutUI(dm), [UI_KEY]: JSON.parse(JSON.stringify(f.dataModel[UI_KEY] ?? {})) });
		for (const t of f.toggles) syncToggle(surface, t);
	}

	const answered = $derived(reply ?? sent);

	$effect(() => {
		let parsed: Form;
		try {
			parsed = parseForm(src);
		} catch (e) {
			error = e instanceof Error ? e.message : String(e);
			return;
		}
		form = parsed;
	});

	// Mount once the form parsed and the host exists. The renderer is loaded on
	// first use, so a chat without forms never downloads it.
	// The import is async: `mounting` keeps a re-run from starting a second
	// mount meanwhile, and `destroyed` drops a mount whose card is already gone
	// (nothing would dispose of it).
	let mounting = false;
	let destroyed = false;
	$effect(() => {
		if (!form || !host || processor || mounting) return;
		mounting = true;
		const f = form;
		const el = host;
		void (async () => {
			try {
				const [{ MessageProcessor }, basic] = await Promise.all([
					import('@a2ui/web_core'),
					import('@a2ui/web_core/catalogs/basic/v1'),
					import('@a2ui/lit') // registers <a2ui-surface>
				]);
				if (destroyed) return;
				basic.injectBasicCatalogStyles(document);
				// Text renders markdown: amplio's own (sanitized) renderer.
				// A form's text is a question and its options: plain text (only
				// **bold** kept), so no HTML, link, image or media in it is drawn.
				basic.setMarkdownRenderer(async (md: string) => formText(md));
				const p = new MessageProcessor([basic.basicCatalog as any], (a) => void submit(a), {
					version: '1.0'
				});
				p.processMessages(f.messages as any);
				const surface = p.model.getSurface(f.surfaceId);
				if (!surface) throw new Error('surface not created');
				for (const t of f.toggles) {
					subs.push(surface.dataModel.subscribe(t.open, () => syncToggle(surface, t)));
					subs.push(surface.dataModel.subscribe(t.text, () => syncToggle(surface, t)));
					syncToggle(surface, t);
				}
				if (answered) restore(surface, f, answered.dataModel);
				const s = document.createElement('a2ui-surface') as HTMLElement & { surface: unknown };
				s.surface = surface;
				el.replaceChildren(s);
				processor = p;
				splitter = new MutationObserver(() => splitDescriptions(el));
				splitter.observe(el, { childList: true, subtree: true });
				splitDescriptions(el);
				mounted = true;
			} catch (e) {
				error = e instanceof Error ? e.message : String(e);
			}
		})();
	});

	// A reply that arrives later (another tab, a reload) shows its choices.
	$effect(() => {
		const r = reply;
		const surface = r && processor && form ? processor.model.getSurface(form.surfaceId) : null;
		if (surface && form && r) restore(surface, form, r.dataModel);
	});

	async function submit(a: { name: string; surfaceId: string; context: Record<string, unknown> }) {
		if (!form || answered || sending || !onReply || !mounted) return;
		const surface = processor?.model.getSurface(form.surfaceId);
		const r: Reply = {
			surfaceId: form.surfaceId,
			action: a.name,
			context: a.context ?? {},
			dataModel: withoutUI(surface?.dataModel.get('/') ?? {})
		};
		sending = true;
		sendError = '';
		try {
			await onReply(replyMessage(form, r));
			sent = r;
		} catch (e) {
			// The form stays open, the button back to Submit, to retry.
			const why = e instanceof Error ? e.message : String(e ?? '');
			sendError = why ? `Not sent: ${why}` : 'Not sent';
		} finally {
			sending = false;
		}
	}

	// Keyboard, for a form you answer without the mouse: a digit picks that
	// option of the focused picker (or the first one), and Ctrl/Cmd+Enter
	// sends the form. A plain Enter is the browser's: on a chip it presses the
	// chip, never sends a half-filled form.
	function onKey(e: KeyboardEvent) {
		if (!host || answered || sending || !onReply || e.altKey) return;
		const t = e.target as HTMLElement;
		const typing = t.matches('input[type="text"], input:not([type]), textarea');
		if (e.key === 'Enter') {
			if (!(e.ctrlKey || e.metaKey)) return;
			e.preventDefault();
			e.stopPropagation();
			if (form?.submit) void submitForm();
			else {
				const buttons = host.querySelectorAll<HTMLButtonElement>('a2ui-basic-button button');
				if (buttons.length === 1) buttons[0].click();
			}
			return;
		}
		if (typing || e.ctrlKey || e.metaKey || !/^[1-9]$/.test(e.key)) return;
		const picker = t.closest('a2ui-choicepicker') ?? host.querySelector('a2ui-choicepicker');
		const opts = picker?.querySelectorAll<HTMLElement>('.a2ui-option-input, .a2ui-chip');
		const opt = opts?.[Number(e.key) - 1];
		if (opt) {
			// Handled here: keep the page's type-to-focus-the-composer away.
			e.preventDefault();
			e.stopPropagation();
			opt.click();
			opt.focus();
		}
	}

	// "+ Add detail" opens its field focused, so you can type at once.
	function onClick(e: MouseEvent) {
		const chip = (e.target as HTMLElement).closest?.(".a2ui-chips-group[aria-label='Add detail'] .a2ui-chip");
		if (!chip || !host) return;
		requestAnimationFrame(() => {
			if (chip.getAttribute('aria-pressed') !== 'true') return;
			const field = [...host!.querySelectorAll<HTMLElement>("input[aria-label='Detail']")].find(
				(f) => chip.compareDocumentPosition(f) & Node.DOCUMENT_POSITION_FOLLOWING && f.offsetParent
			);
			field?.focus();
		});
	}

	// The chat-drawn Submit of a macro form (Form.submit).
	function submitForm() {
		if (form) return submit({ name: 'submit', surfaceId: form.surfaceId, context: {} });
	}

	onDestroy(() => {
		destroyed = true;
		splitter?.disconnect();
		for (const s of subs) s.unsubscribe();
		processor?.dispose?.();
	});
</script>

{#if error}
	<!-- Not the raw JSON in your face: a line saying a form couldn't be shown
	     and why, with the block folded underneath for the curious. -->
	<details class="a2ui-err">
		<summary class="dim small">The agent sent a form that couldn't be shown ({error}).</summary>
		<div class="md">{@html renderMarkdown('```a2ui\n' + src + '\n```')}</div>
	</details>
{:else}
	<!-- svelte-ignore a11y_no_static_element_interactions, a11y_click_events_have_key_events (events bubble from the form's own controls) -->
	<div bind:this={card} class="a2form a2ui-dark" class:answered={!!answered} class:readonly={!onReply} onkeydown={onKey} onclick={onClick}>
		<div bind:this={host} class="a2ui-host" inert={!!answered || sending || !onReply}></div>
		{#if form?.submit}
			<!-- Right-aligned; the button itself says it was sent, at the same
			     size, so nothing moves. A failed send puts it back, with why. -->
			<div class="a2-actions">
				{#if sendError && !answered}<span class="a2-err small" role="alert">{sendError}</span>{/if}
				<button
					type="button"
					class="primary a2-submit"
					class:done={!!answered && !sending}
					disabled={!!answered || sending || !onReply || !mounted}
					onclick={submitForm}
				>
					{#if sending}Sending…{:else if answered}<CheckCircleIcon size={13} weight="fill" /> Submitted{:else}{form.submit.label}{/if}
				</button>
			</div>
		{:else if answered}
			<div class="a2ui-done small"><CheckCircleIcon size={13} weight="fill" /> Submitted</div>
		{/if}
	</div>
{/if}

<style>
	.a2form {
		/* amplio's palette for the basic catalog (its vars are zero-specificity). */
		--a2ui-color-background: var(--bg-elev);
		--a2ui-color-on-background: var(--text);
		--a2ui-color-surface: var(--bg-elev2);
		--a2ui-color-on-surface: var(--text);
		--a2ui-color-primary: var(--accent);
		--a2ui-color-on-primary: var(--on-accent);
		--a2ui-color-secondary: var(--bg-elev2);
		--a2ui-color-on-secondary: var(--text);
		--a2ui-color-border: var(--border);
		--a2ui-color-input: var(--bg);
		--a2ui-color-on-input: var(--text);
		--a2ui-text-color-text: var(--text);
		--a2ui-text-caption-color: var(--text-dim);
		--a2ui-choicepicker-label-color: var(--text-strong);
		--a2ui-choicepicker-chip-background-selected: var(--accent);
		--a2ui-textfield-color-border-focus: var(--accent-dim);
		--a2ui-border-radius: var(--radius-sm);
		--a2ui-font-size-s: var(--fs-md);
		--a2ui-font-size-xs: var(--fs-sm);
		--a2ui-label-font-size: var(--fs-md);
		/* Dense, like the rest of the chat: a 6px rhythm instead of the
		   catalog's 8–16px, and a compact button like amplio's own. */
		--a2ui-spacing-m: 6px;
		--a2ui-spacing-s: 4px;
		--a2ui-spacing-xs: 2px;
		--a2ui-column-gap: 6px;
		--a2ui-row-gap: 8px;
		--a2ui-button-margin: 0;
		/* The chat's small secondary button ("Load older messages"): --fs-sm
		   text, 0.3rem 0.85rem padding, about 30px tall. */
		--a2ui-button-padding: 0.3rem 0.85rem;
		--a2ui-button-border-radius: var(--radius-sm);
		--a2ui-button-font-weight: 500;
		--a2ui-choicepicker-label-font-weight: normal;
		--a2ui-choicepicker-chip-padding: 2px 10px;
		position: relative;
		color-scheme: dark;
		margin: 6px 0;
		padding: 10px 12px;
		/* As wide as the form needs, so a short form doesn't leave half the
		   card empty: at least a comfortable minimum, at most the old width. */
		width: fit-content;
		min-width: min(340px, 100%);
		box-sizing: border-box;
		max-width: min(560px, 100%);
		border: 1px solid var(--border);
		border-radius: var(--radius-md);
		background: var(--bg-elev);
	}
	/* A ChoiceList row: label left, chips right. The chips group otherwise
	   takes the row's free space and squeezes the label. */
	.a2form :global(a2ui-basic-row > a2ui-choicepicker),
	.a2form :global(a2ui-basic-row > a2ui-choicepicker > .a2ui-choice-picker) {
		flex: none;
		width: auto;
	}
	/* Text at the options' size (formText draws it as plain text, so no
	   <p>); a question title (bold only) is semibold body text, not a
	   heading. */
	.a2form :global(.a2ui-text-body) {
		font-size: var(--fs-md);
		line-height: 1.5;
	}
	.a2form :global(.a2ui-text-body > strong:only-child) {
		font-weight: 600;
		color: var(--text-strong);
	}
	/* Several questions: each its own block, set off from the previous one by
	   more room than a title has to its options, and a faint line. */
	.a2form :global(a2ui-surface > a2ui-basic-column > a2ui-basic-column + a2ui-basic-column) {
		margin-top: 6px;
		padding-top: 10px;
		border-top: 1px solid color-mix(in srgb, var(--border) 70%, transparent);
	}
	/* A bit more air under a question (6px gap -> 10px) and above the
	   button row (-> 12px); the rest keeps the 6px rhythm. */
	.a2form :global(a2ui-basic-text + a2ui-choicepicker),
	.a2form :global(a2ui-basic-text + a2ui-basic-textfield),
	.a2form :global(a2ui-basic-text + a2ui-basic-row) {
		margin-top: 4px;
	}
	.a2form :global(a2ui-basic-column > a2ui-basic-button),
	.a2form :global(a2ui-basic-row:has(> a2ui-basic-button)) {
		margin-top: 6px;
	}
	/* A radio/checkbox list: a grid of [fixed control column | text column].
	   The control keeps its size (no flex shrink), lines up with the question
	   text, and is centred on the first line of its text; wrapped lines hang
	   under the text, and a description (the label's second line) is muted. */
	.a2form :global(.a2ui-options-group) {
		--a2form-box: 14px;
		--a2form-box-gap: 8px;
		gap: 4px;
	}
	.a2form :global(.a2ui-option-label) {
		display: grid;
		grid-template-columns: var(--a2form-box) minmax(0, 1fr);
		column-gap: var(--a2form-box-gap);
		align-items: start;
		line-height: 1.45;
	}
	.a2form :global(.a2ui-option-input) {
		width: var(--a2form-box);
		height: var(--a2form-box);
		/* centred on the first line's glyphs, which sit ~0.15em below the
		   middle of the line box */
		margin: calc((1lh - var(--a2form-box)) / 2 + 0.15em) 0 0;
		accent-color: var(--accent);
	}
	.a2form :global(.a2form-desc) {
		display: block;
		color: var(--text-dim);
	}
	/* "+ Add detail" under a list starts where the options' text does. */
	.a2form :global(a2ui-choicepicker:has(.a2ui-options-group) + a2ui-choicepicker) {
		margin-left: calc(var(--a2form-box, 14px) + var(--a2form-box-gap, 8px));
	}
	/* Option chips and "+ Add detail" share a row, wrapping like one group. */
	.a2form :global(a2ui-basic-row:has(> a2ui-choicepicker + a2ui-choicepicker)) {
		flex-wrap: wrap;
		gap: 4px;
	}
	/* "+ Add detail" is a quiet toggle, not one of the answers. */
	.a2form :global(.a2ui-chips-group[aria-label='Add detail'] .a2ui-chip) {
		background: transparent;
		border-style: dashed;
		color: var(--text-dim);
	}
	.a2form :global(.a2ui-chips-group[aria-label='Add detail'] .a2ui-chip[aria-pressed='true']) {
		color: var(--text);
		border-color: var(--accent-dim);
	}
	/* A hidden detail field takes no room. */
	.a2form :global([aria-hidden='true']) {
		display: none;
	}
	.a2form.answered .a2ui-host {
		opacity: 0.75;
	}
	/* On the button row, at its right end, on the button's bottom line: the
	   button is the form's last row, so pin to the card's bottom padding. */
	.a2ui-done {
		position: absolute;
		right: 12px;
		bottom: 10px;
		line-height: 1;
		display: flex;
		align-items: flex-end;
		gap: 4px;
		color: var(--ok);
	}
	.a2form :global(a2ui-basic-button button),
	.a2form :global(a2ui-basic-button .a2ui-text) {
		font-size: var(--fs-sm);
		line-height: 1.5;
	}
	.a2ui-err {
		margin-top: 2px;
	}
	.a2-actions {
		display: flex;
		justify-content: flex-end;
		align-items: center;
		gap: 10px;
		margin-top: 12px;
	}
	/* The chat's small secondary button size ("Load older messages"), as wide
	   as its label: it grows a little into "✓ Submitted", and being
	   right-aligned, only its left edge moves. */
	.a2-submit {
		display: inline-flex;
		align-items: center;
		justify-content: center;
		gap: 4px;
		font-size: var(--fs-sm);
		line-height: 1.5;
		padding: 0.3rem 0.6rem;
		font-weight: 500;
	}
	.a2-submit.done,
	.a2-submit.done:disabled {
		opacity: 1;
		background: transparent;
		border-color: color-mix(in srgb, var(--ok) 45%, var(--border));
		color: var(--ok);
	}
	.a2-err {
		color: var(--err);
	}
</style>
