/**
 * Copyright 2026 Google LLC
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

// A2UI forms in the chat ([chat] a2ui): a chatbot reply may carry an ```a2ui
// fenced block of A2UI v1.0 messages; the chat draws it with the basic catalog
// and the operator's submit comes back as their next message — a readable
// summary plus an ```a2ui-reply block with the data model.
//
// This module is the pure part (no DOM, no renderer): splitting a reply into
// prose and form blocks, checking a block against the allowlist, lowering the
// chat's macros to basic-catalog primitives, and writing / reading the reply.
//
// Macros: rather than hand-writing component trees, the chatbot names one of a
// few high-level components (ChoiceList, PickOne, PickMany, Confirm,
// ShortAnswer) as an ordinary component; expandMacros lowers it to primitives
// before the renderer sees it, as A2UI's MacroExpander does at transport time
// in the Python SDK. Done here, client-side, because the chat is the only
// renderer, the transcript keeps the chatbot's compact form, and the server
// stays out of it.

export const BASIC_CATALOG_ID = 'https://a2ui.org/specification/v1_0/catalogs/basic/catalog.json';

// Size limits: a form is a short question, not an app. The component cap
// counts what the agent wrote (a macro is one component, however many it
// expands to); MAX_EXPANDED is only a backstop on what the renderer gets.
export const MAX_BLOCK_BYTES = 16_000;
export const MAX_COMPONENTS = 80;
const MAX_EXPANDED = 1_000;

// The basic-catalog components a form may use: inputs, text and layout. No
// Image/Video/AudioPlayer/Icon (URLs), no Modal/Tabs, no List (data-driven
// repetition a choice doesn't need), no Slider/DateTimeInput (no macro uses
// them).
const ALLOWED = new Set(['Text', 'Column', 'Row', 'Card', 'Divider', 'Button', 'CheckBox', 'ChoicePicker', 'TextField']);

const MACROS = new Set(['ChoiceList', 'PickOne', 'PickMany', 'Confirm', 'ShortAnswer']);

export type Segment = { kind: 'md'; text: string } | { kind: 'a2ui'; src: string };

// splitBlocks cuts a reply into markdown runs and ```a2ui blocks (fence at the
// start of a line; an unterminated fence is left to markdown, so a block still
// streaming in renders as code until it closes).
export function splitBlocks(text: string): Segment[] {
	const out: Segment[] = [];
	const re = /^```a2ui[ \t]*\r?\n([\s\S]*?)\r?\n```[ \t]*$/gm;
	let last = 0;
	for (let m; (m = re.exec(text)); ) {
		if (m.index > last) out.push({ kind: 'md', text: text.slice(last, m.index) });
		out.push({ kind: 'a2ui', src: m[1] });
		last = m.index + m[0].length;
	}
	if (last < text.length) out.push({ kind: 'md', text: text.slice(last) });
	return out;
}

export function hasBlock(text: string): boolean {
	return /^```a2ui[ \t]*$/m.test(text);
}

// surfaceIdOf is a block's surface id, read without parsing the block (which
// may not parse).
export function surfaceIdOf(src: string): string {
	return /"surfaceId"\s*:\s*"([^"]*)"/.exec(src)?.[1] ?? '';
}

type Json = Record<string, unknown>;
type Comp = Json & { id: string; component: string };

// A parsed form: one surface, its components (macros lowered) and data model.
export interface Form {
	surfaceId: string;
	components: Comp[];
	dataModel: Json;
	messages: Json[]; // what the renderer processes
	names: Names;
	toggles: Toggle[];
	// The Submit of a macro form, which the chat draws itself (to show the
	// sending state and errors); null for a raw form that brings its own
	// Button.
	submit: { label: string } | null;
}

// How the reply's summary names what the macros drew.
export interface Names {
	// Inputs by component id: "Q: <question>", or a ChoiceList item's "1. <label>".
	inputs: Record<string, string>;
	// Lines shown above a group (a ChoiceList's question), by component id.
	headings: Record<string, string>;
	// Option labels without their descriptions, by picker id then value.
	options: Record<string, Record<string, string>>;
	// A picker's detail, by picker id: the data path of its text field.
	detail: Record<string, string>;
	// Inputs the summary leaves out (a picker's detail field, folded into the
	// picker's line; the "+ Add detail" toggle), and inputs it shows only when
	// filled (a ChoiceList's detail).
	skip: Record<string, true>;
	optional: Record<string, true>;
}

// UI_KEY holds UI-only state in the data model (which detail fields are open),
// left out of the reply.
export const UI_KEY = '_ui';
export const OPEN = 'open';

// A show-when rule the chat keeps up to date: the detail field whose hidden
// flag is at `flag` shows while its "+ Add detail" toggle at `open` is on, or
// while it has text (`text`).
export interface Toggle {
	open: string;
	text: string;
	flag: string;
}

// parseForm reads a block (a JSON array of messages, one message, or one per
// line), lowers macros and checks the result. Throws with a short reason; the
// caller then shows that the form couldn't be drawn.
export function parseForm(src: string): Form {
	if (new TextEncoder().encode(src).length > MAX_BLOCK_BYTES) throw new Error('form too large');
	let msgs: unknown;
	try {
		msgs = JSON.parse(src);
	} catch {
		try {
			msgs = src.split('\n').filter((l) => l.trim()).map((l) => JSON.parse(l));
		} catch {
			throw new Error('not valid JSON');
		}
	}
	const list = (Array.isArray(msgs) ? msgs : [msgs]) as Json[];
	let surfaceId = '';
	const comps = new Map<string, Comp>();
	let dataModel: Json = {};
	for (const m of list) {
		if (!m || typeof m !== 'object') throw new Error('message is not an object');
		const body = (m.createSurface ?? m.updateComponents ?? m.updateDataModel) as Json | undefined;
		const keys = Object.keys(m).filter((k) => k !== 'version');
		if (!body || keys.length !== 1) throw new Error(`unsupported message: ${keys.join(',')}`);
		const sid = String(body.surfaceId ?? '');
		if (!sid || (surfaceId && sid !== surfaceId)) throw new Error('one surface per form');
		surfaceId = sid;
		if (m.createSurface && body.catalogId && body.catalogId !== BASIC_CATALOG_ID)
			throw new Error('only the basic catalog');
		const listed = body.components;
		if (listed !== undefined && !Array.isArray(listed)) throw new Error('components must be a list');
		for (const c of (listed as unknown[] | undefined) ?? []) flatten(c, comps, `c${comps.size}`);
		if (body.dataModel && typeof body.dataModel === 'object') dataModel = { ...dataModel, ...(body.dataModel as Json) };
		if (m.updateDataModel) {
			const p = String(body.path ?? '/');
			if (p === '/' || p === '') dataModel = { ...(body.value as Json) };
			else setPath(dataModel, p, body.value);
		}
	}
	if (!surfaceId) throw new Error('no surface');
	if (comps.size > MAX_COMPONENTS) throw new Error(`too many components (over ${MAX_COMPONENTS})`);
	checkTree(comps);
	const written = renameIds([...comps.values()]);
	if (Object.hasOwn(dataModel, UI_KEY)) throw new Error(`"${UI_KEY}" is reserved`);
	const names: Names = { inputs: {}, headings: {}, options: {}, detail: {}, skip: {}, optional: {} };
	const toggles: Toggle[] = [];
	const host: { submit: { label: string } | null } = { submit: null };
	const expanded = expandMacros(written, dataModel, names, toggles, host);
	if (!expanded.some((c) => c.id === 'root')) throw new Error('no root component');
	if (expanded.length > MAX_EXPANDED) throw new Error('form too large');
	for (const c of expanded) {
		if (!ALLOWED.has(c.component)) throw new Error(`component not allowed: ${c.component}`);
		checkNoCalls(c);
	}
	return {
		surfaceId,
		components: expanded,
		dataModel,
		names,
		toggles,
		submit: host.submit,
		messages: [
			{
				version: '1.0',
				createSurface: { surfaceId, catalogId: BASIC_CATALOG_ID, components: expanded, dataModel }
			}
		]
	};
}

// flatten adds a component, and any components written inline in its
// `children` or `child` (agents often nest them instead of naming them by
// id), to the flat list A2UI wants, replacing each inline one by its id.
// Returns the component's id.
function flatten(raw: unknown, comps: Map<string, Comp>, fallbackId: string): string {
	if (!raw || typeof raw !== 'object' || Array.isArray(raw)) throw new Error('component is not an object');
	const c = { ...(raw as Json) };
	if (typeof c.component !== 'string') throw new Error('component without a type');
	const id = typeof c.id === 'string' && c.id ? c.id : fallbackId;
	if (comps.has(id)) throw new Error(`two components share the id "${id}"`);
	c.id = id;
	comps.set(id, c as Comp); // claim the id before the children take theirs
	if (c.children !== undefined && !Array.isArray(c.children)) throw new Error('children must be a list of ids');
	if (Array.isArray(c.children))
		c.children = c.children.map((k, i) => (typeof k === 'string' ? k : flatten(k, comps, `${id}_${i + 1}`)));
	if (c.child && typeof c.child === 'object') c.child = flatten(c.child, comps, `${id}_child`);
	return id;
}

// refs is a component's references to others (its children and child).
function refs(c: Comp): string[] {
	const out = Array.isArray(c.children) ? (c.children as unknown[]).filter((k): k is string => typeof k === 'string') : [];
	if (typeof c.child === 'string') out.push(c.child);
	return out;
}

// checkTree requires the components to form one tree under root: every
// reference names a component, nothing refers back to an ancestor, and every
// component is reachable from root. (A2UI would draw some of this, but the
// summary and speech walk the tree, and a stray component is a mistake.)
function checkTree(comps: Map<string, Comp>): void {
	if (!comps.has('root')) throw new Error('no root component');
	const seen = new Set<string>();
	const walk = (id: string, path: Set<string>) => {
		const c = comps.get(id);
		if (!c) throw new Error(`unknown component "${id}"`);
		if (path.has(id)) throw new Error(`components loop through "${id}"`);
		if (seen.has(id)) throw new Error(`component "${id}" has two parents`);
		seen.add(id);
		path.add(id);
		for (const k of refs(c)) walk(k, path);
		path.delete(id);
	};
	walk('root', new Set());
	for (const id of comps.keys()) if (!seen.has(id)) throw new Error(`component "${id}" isn't under root`);
}

// renameIds rewrites the agent's component ids to identifiers ([A-Za-z0-9_],
// not starting with a digit; A2UI v1.0 wants UAX #31 identifiers), keeping
// them unique and updating every reference. "root" stays.
function renameIds(comps: Comp[]): Comp[] {
	const map = new Map<string, string>();
	const taken = new Set<string>();
	for (const c of comps) {
		let base = c.id.replace(/[^A-Za-z0-9_]/g, '_');
		if (!/^[A-Za-z_]/.test(base)) base = `c_${base}`;
		let id = base;
		for (let n = 2; taken.has(id); n++) id = `${base}_${n}`;
		taken.add(id);
		map.set(c.id, id);
	}
	return comps.map((c) => {
		const o: Comp = { ...c, id: map.get(c.id)! };
		if (Array.isArray(c.children)) o.children = (c.children as string[]).map((k) => map.get(k) ?? k);
		if (typeof c.child === 'string') o.child = map.get(c.child) ?? c.child;
		return o;
	});
}

// checkNoCalls rejects function calls (openUrl and friends): a form only
// collects choices. Links and images in its text aren't drawn (see A2uiForm).
function checkNoCalls(v: unknown): void {
	if (Array.isArray(v)) v.forEach(checkNoCalls);
	else if (v && typeof v === 'object') {
		for (const [k, x] of Object.entries(v)) {
			if (k === '@call' || k === 'functionCall') throw new Error('function calls are not allowed');
			checkNoCalls(x);
		}
	}
}

// setPath writes value at a JSON-pointer-ish path. The path may come from the
// agent's updateDataModel, so prototype keys are refused (no pollution) and a
// non-object on the way is replaced rather than written into.
const FORBIDDEN = new Set(['__proto__', 'constructor', 'prototype']);
function setPath(obj: Json, path: string, value: unknown): void {
	const parts = path.split('/').filter(Boolean);
	if (parts.some((p) => FORBIDDEN.has(p))) throw new Error('bad data path');
	let o = obj;
	for (const p of parts.slice(0, -1)) {
		const next = Object.hasOwn(o, p) ? o[p] : undefined;
		if (!next || typeof next !== 'object' || Array.isArray(next)) o[p] = {};
		o = o[p] as Json;
	}
	if (parts.length) o[parts[parts.length - 1]] = value;
}

// ---- macros ----

const text = (id: string, t: string, variant?: string): Comp =>
	({ id, component: 'Text', text: t, ...(variant ? { variant } : {}) });
// Text renders markdown; a label is plain text ("1. Foo" is not a list).
const mdEscape = (s: string): string => s.replace(/([\\`*_[\]#<>|~])/g, '\\$1').replace(/^(\d+)\./, '$1\\.');
const str = (v: unknown, d = ''): string => (typeof v === 'string' ? v : d);
const safeKey = (v: unknown, i: number): string => {
	const s = String(v ?? '').replace(/[^A-Za-z0-9_-]/g, '_');
	return s && !FORBIDDEN.has(s) ? s : `item${i + 1}`;
};

// Options this short (and this few) are drawn as chips rather than a list.
const CHIP_MAX_OPTIONS = 6;
const CHIP_MAX_LABEL = 24;

// QUESTION_MAX bounds how much of a question the reply's summary quotes.
const QUESTION_MAX = 100;
const quote = (q: string): string => {
	const t = q.replace(/\s+/g, ' ').trim();
	return t.length > QUESTION_MAX ? `${t.slice(0, QUESTION_MAX - 1).trimEnd()}…` : t;
};

// What every macro's expansion shares (see expandMacros).
interface Shared {
	dataModel: Json;
	names: Names;
	toggles: Toggle[];
	ui: Json; // dataModel[UI_KEY]
	keys: Set<string>; // data keys taken, so two questions never share one
}

// One macro instance being expanded: the parts every macro has (its question
// above, its body, the root Column's children) and the helpers they use.
class Macro {
	readonly id: string;
	readonly own: boolean; // the macro is the whole form
	readonly question: string;
	readonly qName: string; // "Q: …" / "Q2: …" for the summary
	readonly base: string; // its data path: "/answers" for the root, else "/<id>"
	readonly head: Comp[] = [];
	readonly body: Comp[] = [];
	readonly kids: string[] = [];

	readonly c: Comp;
	readonly s: Shared;

	// n is its number in a form of several questions, 0 when it is the form.
	constructor(c: Comp, s: Shared, n: number) {
		this.c = c;
		this.s = s;
		this.id = c.id;
		this.own = c.id === 'root';
		this.question = str(c.question);
		const q = this.question;
		this.qName = q ? `Q${n > 0 ? n : ''}: ${quote(q)}` : '';
		if (q) this.head.push(text(`${this.id}__q`, `**${n > 0 ? `${n}\\. ` : ''}${mdEscape(q)}**`));
		// Any macro's optional one-line context under the question, drawn the
		// same way everywhere (a caption, like a ChoiceList item's hint).
		if (str(c.detail)) this.head.push(text(`${this.id}__d`, str(c.detail), 'caption'));
		this.kids.push(...this.head.map((h) => h.id));
		this.base = `/${this.key(this.own ? 'answers' : safeKey(this.id, 0))}`;
	}

	// key claims a top-level data key for this macro.
	key(k: string): string {
		if (k === UI_KEY || this.s.keys.has(k)) throw new Error(`two questions share the data key "${k}"`);
		this.s.keys.add(k);
		return k;
	}

	// The accessible name of the macro's input: its question.
	get a11y(): Json {
		return this.question ? { label: quote(this.question) } : {};
	}

	// addDetail adds the "+ Add detail" toggle and the one-line field it
	// opens, stored as <key>_other. For a picker (pick) the detail goes with
	// its answer: with chips the toggle ends the row of options, under a list
	// it is the list's last row; this places the picker too. A ChoiceList
	// (pick null) has one detail for the whole question, after its rows,
	// summarized as "Detail: …".
	addDetail(pick: string | null, chips: boolean): void {
		const { id, s } = this;
		const key = this.key(`${this.base.slice(1)}_other`);
		const flag = `/${UI_KEY}/${key}_hidden`;
		const open = `/${UI_KEY}/${key}_open`;
		s.dataModel[key] ??= '';
		s.ui[`${key}_hidden`] = true;
		s.ui[`${key}_open`] = [];
		this.body.push(
			{
				id: `${id}__more`,
				component: 'ChoicePicker',
				label: '',
				variant: 'multipleSelection',
				displayStyle: 'chips',
				options: [{ label: '+ Add detail', value: OPEN }],
				value: { '@path': open },
				accessibility: { label: 'Add detail' }
			},
			{
				id: `${id}__other`,
				component: 'TextField',
				label: '',
				placeholder: 'Add a detail (optional)',
				variant: 'shortText',
				value: { '@path': `/${key}` },
				accessibility: { label: 'Detail', hidden: { '@path': flag } }
			}
		);
		s.names.skip[`${id}__more`] = true;
		s.toggles.push({ open, text: `/${key}`, flag });
		if (!pick) {
			s.names.inputs[`${id}__other`] = 'Detail';
			s.names.optional[`${id}__other`] = true;
			this.kids.push(`${id}__more`, `${id}__other`);
			return;
		}
		s.names.detail[pick] = `/${key}`;
		s.names.skip[`${id}__other`] = true;
		if (chips) {
			this.body.push({ id: `${id}__opts`, component: 'Row', children: [pick, `${id}__more`], align: 'center', justify: 'start' });
			this.kids.push(`${id}__opts`, `${id}__other`);
		} else this.kids.push(pick, `${id}__more`, `${id}__other`);
	}

	// picker adds a choice of options, with its detail unless the agent turned
	// it off (other: false).
	picker(options: { label: string; value: string }[], multi: boolean, chips: boolean): void {
		const pick = `${this.id}__pick`;
		this.body.push({
			id: pick,
			component: 'ChoicePicker',
			label: '',
			accessibility: this.a11y,
			...(chips ? { displayStyle: 'chips' } : {}),
			variant: multi ? 'multipleSelection' : 'mutuallyExclusive',
			options,
			value: { '@path': this.base }
		});
		if (this.qName) this.s.names.inputs[pick] = this.qName;
		this.s.dataModel[this.base.slice(1)] ??= [];
		if (this.c.other !== false) this.addDetail(pick, chips);
		else this.kids.push(pick);
	}

	components(): Comp[] {
		return [{ id: this.id, component: 'Column', children: this.kids }, ...this.head, ...this.body];
	}
}

function choiceList(m: Macro): void {
	const { c, id, s } = m;
	const items = (Array.isArray(c.items) ? c.items : []) as Json[];
	const choices = (Array.isArray(c.choices) && c.choices.length ? c.choices : ['Do', 'Skip']).map(String);
	const answers: Json = {};
	if (m.qName) s.names.headings[id] = m.qName;
	items.forEach((it, i) => {
		const key = safeKey(it.id ?? i + 1, i);
		const cid = `${id}__i${i}`;
		// Rows are numbered; item ids (often words) stay in the data.
		const itemLabel = `${i + 1}. ${str(it.label)}`;
		// One row per item: its label (and hint) left, the choices right.
		const info = [text(`${cid}_l`, mdEscape(itemLabel))];
		if (str(it.hint)) info.push(text(`${cid}_h`, str(it.hint), 'caption'));
		m.body.push(
			{ id: cid, component: 'Row', children: [`${cid}_info`, `${cid}_pick`], align: 'center', justify: 'spaceBetween' },
			{ id: `${cid}_info`, component: 'Column', children: info.map((t) => t.id), weight: 1 },
			...info,
			{
				id: `${cid}_pick`,
				component: 'ChoicePicker',
				label: '',
				accessibility: { label: itemLabel },
				variant: c.multi ? 'multipleSelection' : 'mutuallyExclusive',
				displayStyle: 'chips',
				options: choices.map((ch) => ({ label: ch, value: ch })),
				value: { '@path': `${m.base}/${key}` }
			}
		);
		s.names.inputs[`${cid}_pick`] = quote(itemLabel);
		m.kids.push(cid);
		answers[key] = c.default != null ? [String(c.default)] : [];
	});
	s.dataModel[m.base.slice(1)] ??= answers;
	if (c.other !== false) m.addDetail(null, false);
}

function pick(m: Macro): void {
	const opts = (Array.isArray(m.c.options) ? m.c.options : []) as Json[];
	// Short options without descriptions read best as a row of chips;
	// anything longer keeps one option per line.
	const chips = opts.length <= CHIP_MAX_OPTIONS && opts.every((o) => !str(o.description) && str(o.label).length <= CHIP_MAX_LABEL);
	const values = opts.map((o, i) => safeKey(o.id ?? i + 1, i));
	m.picker(
		opts.map((o, i) => ({
			// The description on its own line, which the chat mutes (an option
			// label is one plain string).
			label: str(o.description) ? `${str(o.label)}\n${str(o.description)}` : str(o.label),
			value: values[i]
		})),
		m.c.component === 'PickMany',
		chips
	);
	m.s.names.options[`${m.id}__pick`] = Object.fromEntries(opts.map((o, i) => [values[i], str(o.label)]));
}

// A Confirm is two chips, like any other choice: the answer is its label
// (["Yes"]) in the data model, as for PickOne.
function confirm(m: Macro): void {
	const yes = str(m.c.confirmLabel, 'Yes');
	const no = str(m.c.cancelLabel, 'No');
	m.picker([yes, no].map((v) => ({ label: v, value: v })), false, true);
}

function shortAnswer(m: Macro): void {
	const field = `${m.id}__ans`;
	m.body.push({
		id: field,
		component: 'TextField',
		label: str(m.c.label, m.question ? '' : 'Answer'),
		accessibility: m.a11y,
		placeholder: str(m.c.placeholder),
		variant: 'longText',
		value: { '@path': m.base }
	});
	if (m.qName) m.s.names.inputs[field] = m.qName;
	m.s.dataModel[m.base.slice(1)] ??= '';
	m.kids.push(field);
}

const BUILD: Record<string, (m: Macro) => void> = {
	ChoiceList: choiceList,
	PickOne: pick,
	PickMany: pick,
	Confirm: confirm,
	ShortAnswer: shortAnswer
};

// expandMacros replaces each macro instance with its primitive subtree (the
// instance's id becomes the subtree's root id) and seeds the data model the
// subtree binds to. Other components pass through.
//
// A macro at the root is a whole form; macros under a root Column are the
// questions of one form, numbered in the order the root lists them. Either
// way the form gets one Submit, which the chat draws (host.submit), unless a
// raw form brings its own Button.
//
// Every choice has a "+ Add detail" for free text unless the agent turns it
// off (other: false); there is no form-level note.
export function expandMacros(
	comps: Comp[],
	dataModel: Json,
	names: Names = { inputs: {}, headings: {}, options: {}, detail: {}, skip: {}, optional: {} },
	toggles: Toggle[] = [],
	host: { submit: { label: string } | null } = { submit: null }
): Comp[] {
	const out: Comp[] = [];
	const rootKids = comps.find((c) => c.id === 'root')?.children;
	const order = (Array.isArray(rootKids) ? rootKids : []).filter((k) => comps.some((c) => c.id === k && MACROS.has(c.component)));
	const s: Shared = { dataModel, names, toggles, ui: (dataModel[UI_KEY] ??= {}) as Json, keys: new Set() };
	let macros = 0;
	for (const c of comps) {
		if (!MACROS.has(c.component)) {
			out.push(c);
			continue;
		}
		macros++;
		const m = new Macro(c, s, c.id === 'root' ? 0 : order.indexOf(c.id) + 1);
		BUILD[c.component](m);
		if (m.own) host.submit = { label: str(c.submitLabel, 'Submit') };
		out.push(...m.components());
	}
	if (macros && !host.submit && !out.some((c) => c.component === 'Button')) host.submit = { label: 'Submit' };
	if (!Object.keys(s.ui).length) delete dataModel[UI_KEY];
	return out;
}

// ---- the reply ----

export interface Reply {
	surfaceId: string;
	action: string;
	context: Json;
	dataModel: Json;
}

const optionName = (m: Record<string, string> | undefined, v: unknown): string | undefined =>
	m && typeof v === 'string' && Object.hasOwn(m, v) ? m[v] : undefined;
const pathOf = (v: unknown): string | undefined =>
	v && typeof v === 'object' && typeof (v as Json)['@path'] === 'string' ? ((v as Json)['@path'] as string) : undefined;

function getPath(obj: Json, path: string): unknown {
	let o: unknown = obj;
	for (const p of path.split('/').filter(Boolean)) o = o && typeof o === 'object' ? (o as Json)[p] : undefined;
	return o;
}

// summarize turns a submit into readable lines, one per input in tree order,
// each naming its question ("Q: Which one? → B"; a ChoiceList quotes its
// question once, then "1. Rename the flag → Do" per item), then the action's
// context. Plain text, so an agent that knows nothing about A2UI still reads
// it; never component ids.
export function summarize(form: Form, dataModel: Json, context: Json): string {
	const byId = new Map(form.components.map((c) => [c.id, c]));
	const lines: string[] = [];
	const seen = new Set<string>();
	let unnamed = 0;
	const walk = (id: string) => {
		const c = byId.get(id);
		if (!c || seen.has(id)) return;
		seen.add(id);
		if (form.names.headings[id]) lines.push(form.names.headings[id]);
		const p = pathOf(c.value);
		if (p && c.component !== 'Text' && !form.names.skip[c.id]) {
			const v = getPath(dataModel, p);
			let shown: string;
			if (c.component === 'ChoicePicker') {
				const opts = (c.options as { label: string; value: string }[]) ?? [];
				const detailPath = form.names.detail[c.id];
				const sel = (Array.isArray(v) ? v : v == null ? [] : [v]).map(
					(x) => optionName(form.names.options[c.id], x) ?? opts.find((o) => o.value === x)?.label ?? String(x)
				);
				const t = detailPath ? getPath(dataModel, detailPath) : undefined;
				const detail = typeof t === 'string' ? t.trim() : '';
				// "Yes", "Yes, <detail>", or "Other: <detail>".
				shown = sel.length ? sel.join(', ') + (detail ? `, ${detail}` : '') : detail ? `Other: ${detail}` : '—';
			} else if (c.component === 'CheckBox') shown = v ? 'yes' : 'no';
			else shown = v === '' || v == null ? '—' : String(v);
			if (form.names.optional[c.id] && shown === '—') {
				for (const k of (c.children as string[] | undefined) ?? []) walk(k);
				return;
			}
			const a11y = (c.accessibility as Json | undefined)?.label;
			const name =
				form.names.inputs[c.id] ??
				(typeof c.label === 'string' && c.label ? quote(c.label) : typeof a11y === 'string' && a11y ? quote(a11y) : `Answer ${++unnamed}`);
			lines.push(form.names.optional[c.id] ? `${name}: ${shown}` : `${name} → ${shown}`);
		}
		for (const k of (c.children as string[] | undefined) ?? []) walk(k);
		if (typeof c.child === 'string') walk(c.child);
	};
	walk('root');
	for (const [k, v] of Object.entries(context)) lines.push(`${k} → ${typeof v === 'string' ? v : JSON.stringify(v)}`);
	return lines.join('\n');
}

// replyMessage is the operator message a submit sends: the summary, then the
// structured reply in an ```a2ui-reply block.
export function replyMessage(form: Form, r: Reply): string {
	r = { ...r, dataModel: withoutUI(r.dataModel) };
	return `${summarize(form, r.dataModel, r.context)}\n\n\`\`\`a2ui-reply\n${JSON.stringify(r)}\n\`\`\``;
}

// withoutUI is a plain copy of a data model without the chat's UI-only state.
export function withoutUI(dm: Json): Json {
	const { [UI_KEY]: _ui, ...rest } = JSON.parse(JSON.stringify(dm ?? {})) as Json;
	return rest;
}

// parseReply finds the structured reply in an operator message, if any.
export function parseReply(content: string): Reply | null {
	const m = /```a2ui-reply[ \t]*\r?\n([\s\S]*?)\r?\n```/.exec(content);
	if (!m) return null;
	try {
		const r = JSON.parse(m[1]);
		return r && typeof r.surfaceId === 'string' ? (r as Reply) : null;
	} catch {
		return null;
	}
}

// replySummary is the readable part of a reply message (for its bubble).
export function replySummary(content: string): string {
	return content.replace(/\n*```a2ui-reply[\s\S]*?```\s*$/, '');
}

// findReply is the operator's reply to the form with surfaceId in the bubble
// at index `at`: the first later operator message replying to that surface,
// unless a later chatbot bubble asks with the same surface id again first
// (that reply is the new form's). Bubbles are the transcript, oldest first;
// optimistic (unsent) messages are not replies.
export function findReply(bubbles: readonly { kind: string; content: string }[], at: number, surfaceId: string): Reply | null {
	for (let i = at + 1; i < bubbles.length; i++) {
		const b = bubbles[i];
		if (b.kind === 'operator') {
			const r = parseReply(b.content);
			if (r?.surfaceId === surfaceId) return r;
		} else if (b.kind === 'chatbot' && hasBlock(b.content) && splitBlocks(b.content).some((x) => x.kind === 'a2ui' && surfaceIdOf(x.src) === surfaceId)) {
			return null;
		}
	}
	return null;
}

// speechText is a reply as the "Listen" button should hear it: each form
// becomes a sentence naming its questions and their choices, instead of a
// code block (or its JSON).
export function speechText(text: string): string {
	return splitBlocks(text)
		.map((seg) => (seg.kind === 'md' ? seg.text : `\n\n${formSpeech(seg.src)}\n\n`))
		.join('');
}

function formSpeech(src: string): string {
	let form: Form;
	try {
		form = parseForm(src);
	} catch {
		return "There's a form here that couldn't be shown.";
	}
	const byId = new Map(form.components.map((c) => [c.id, c]));
	const parts: string[] = [];
	const seen = new Set<string>();
	const walk = (id: string) => {
		const c = byId.get(id);
		if (!c || seen.has(id)) return;
		seen.add(id);
		if (form.names.headings[id]) parts.push(`${form.names.headings[id].replace(/^Q\d*: /, '')}`);
		const name = form.names.inputs[id];
		if (name && c.component === 'ChoicePicker' && !form.names.skip[id]) {
			const labels = Object.values(form.names.options[id] ?? {});
			const opts = labels.length ? labels : ((c.options as { label: string }[]) ?? []).map((o) => o.label);
			parts.push(name.startsWith('Q') ? `${name.replace(/^Q\d*: /, '')} Choices: ${opts.join(', ')}.` : name);
		} else if (name && c.component === 'TextField' && !form.names.skip[id] && !form.names.optional[id]) {
			parts.push(name.replace(/^Q\d*: /, ''));
		}
		for (const k of (c.children as string[] | undefined) ?? []) walk(k);
	};
	walk('root');
	return parts.length ? `There's a form to answer. ${parts.join(' ')}` : "There's a form to answer.";
}

// formText renders a form's Text as plain text: HTML is escaped, so nothing
// in it (links, images, media, svg) is drawn, and the only formatting kept is
// **bold** (question titles); markdown escapes (\. \*) show their character.
export function formText(md: string): string {
	// Escaped characters are set aside first, so an escaped "*" never closes
	// a bold run.
	const kept: string[] = [];
	const held = md.replace(/\\([\\`*_[\]#|~.!<>-])/g, (_, ch: string) => `\u0000${kept.push(ch) - 1}\u0000`);
	const esc = (t: string) => t.replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;').replace(/"/g, '&quot;');
	return esc(held)
		.replace(/\*\*(.+?)\*\*/g, '<strong>$1</strong>')
		.replace(/\n/g, '<br>')
		.replace(/\u0000(\d+)\u0000/g, (_, i: string) => esc(kept[Number(i)]));
}
