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

import { test } from 'node:test';
import assert from 'node:assert/strict';
import { MessageProcessor } from '@a2ui/web_core';
import { basicCatalog } from '@a2ui/web_core/catalogs/basic/v1';
import { splitBlocks, parseForm, replyMessage, parseReply, replySummary, summarize, findReply, speechText, formText, MAX_COMPONENTS } from './a2uiForms.ts';

const choiceList = JSON.stringify([
	{
		version: '1.0',
		createSurface: {
			surfaceId: 'plan',
			components: [
				{
					id: 'root',
					component: 'ChoiceList',
					question: 'Which should we do?',
					items: [
						{ id: 1, label: 'Rename' },
						{ id: 2, label: 'Test', hint: 'slow' }
					]
				}
			]
		}
	}
]);

test('splitBlocks cuts prose and closed a2ui fences', () => {
	const s = splitBlocks('hi\n```a2ui\n{"a":1}\n```\nbye\n```a2ui\nopen');
	assert.deepEqual(s.map((x) => x.kind), ['md', 'a2ui', 'md']);
	assert.equal((s[1] as { src: string }).src, '{"a":1}');
});

test('ChoiceList lowers to basic primitives and summarizes', () => {
	const f = parseForm(choiceList);
	assert.equal(f.surfaceId, 'plan');
	assert.ok(f.components.every((c) => c.component !== 'ChoiceList'));
	assert.deepEqual(f.dataModel, { answers: { '1': [], '2': [] }, answers_other: '', _ui: { answers_other_hidden: true, answers_other_open: [] } });
	const dm = { answers: { '1': ['Skip'], '2': ['Do'] } };
	assert.equal(summarize(f, dm, {}), 'Q: Which should we do?\n1. Rename → Skip\n2. Test → Do');
	const msg = replyMessage(f, { surfaceId: 'plan', action: 'submit', context: {}, dataModel: dm });
	assert.equal(replySummary(msg), 'Q: Which should we do?\n1. Rename → Skip\n2. Test → Do');
	assert.deepEqual(parseReply(msg)?.dataModel, dm);
});

test('Confirm is two chips sent with Submit; the answer is in the data model', () => {
	const f = parseForm(JSON.stringify({ version: '1.0', createSurface: { surfaceId: 'c', components: [{ id: 'root', component: 'Confirm', question: 'Ship?', cancelLabel: 'Not yet' }] } }));
	const pick = f.components.find((c) => c.id === 'root__pick')!;
	assert.equal(pick.displayStyle, 'chips');
	assert.deepEqual((pick.options as { value: string }[]).map((o) => o.value), ['Yes', 'Not yet']);
	assert.equal(summarize(f, { answers: ['Yes'], answers_other: '' }, {}), 'Q: Ship? → Yes');
	assert.equal(summarize(f, { answers: ['Not yet'], answers_other: 'after the demo' }, {}), 'Q: Ship? → Not yet, after the demo');
});

test('rejects non-basic components, calls, other catalogs', () => {
	const mk = (c: object, extra: object = {}) =>
		JSON.stringify({ version: '1.0', createSurface: { surfaceId: 's', components: [{ id: 'root', ...c }], ...extra } });
	assert.throws(() => parseForm(mk({ component: 'Image', url: 'x' })), /not allowed/);
	// Text with a URL parses (the chat draws form text without links or
	// images); "Data: keep?" is just a question.
	assert.doesNotThrow(() => parseForm(mk({ component: 'Text', text: 'see https://example.com' })));
	assert.doesNotThrow(() => parseForm(mk({ component: 'Text', text: 'Data: keep or drop?' })));
	assert.throws(() => parseForm(mk({ component: 'Text', text: { '@call': 'openUrl', args: {} } })), /function calls/);
	assert.throws(() => parseForm(mk({ component: 'Text', text: 'x' }, { catalogId: 'https://x/c.json' })), /basic catalog/);
	assert.throws(() => parseForm('not json'));
});

test('every macro lowers to messages the v1.0 basic catalog accepts', () => {
	const roots = [
		{ component: 'ChoiceList', question: 'Q', items: [{ id: 1, label: 'a', hint: 'h' }], multi: true },
		{ component: 'PickOne', question: 'Q', options: [{ id: 'x', label: 'X', description: 'd' }] },
		{ component: 'PickMany', question: 'Q', options: [{ id: 'x', label: 'X' }] },
		{ component: 'Confirm', question: 'Q', detail: 'D' },
		{ component: 'ShortAnswer', question: 'Q', placeholder: 'p' }
	];
	for (const r of roots) {
		const f = parseForm(JSON.stringify({ version: '1.0', createSurface: { surfaceId: 's', components: [{ id: 'root', ...r }] } }));
		const p = new MessageProcessor([basicCatalog as never]);
		assert.deepEqual(p.processMessagesWithErrors(f.messages), [], r.component);
		assert.ok(p.model.getSurface('s'), r.component);
	}
});

test('PickOne quotes its question, shortened, and no component ids', () => {
	const q = 'PR #123 (header tweak, 2 lines, merges on approval): what should I do with it today? ' + 'x'.repeat(80);
	const f = parseForm(JSON.stringify({ version: '1.0', createSurface: { surfaceId: 's', components: [
		{ id: 'root', component: 'PickOne', question: q, options: [{ id: 'a', label: 'LGTM', description: 'now' }, { id: 'b', label: 'Later' }] }
	] } }));
	const out = summarize(f, { answers: ['a'] }, {});
	assert.match(out, /^Q: PR #123 \(header tweak.*… → LGTM$/);
	assert.ok(!out.includes('root__'), out);
	assert.ok(out.length < 140, out);
});

test('several questions under a root Column share one Submit and one line each', () => {
	const f = parseForm(JSON.stringify({ version: '1.0', createSurface: { surfaceId: 'w', components: [
		{ id: 'root', component: 'Column', children: ['trip', 'rename', 'notes'] },
		{ id: 'trip', component: 'PickOne', question: 'How to get there?', options: [{ id: 'bus', label: 'Shuttle' }, { id: 'car', label: 'Drive' }] },
		{ id: 'rename', component: 'Confirm', question: 'Rename the flag?', confirmLabel: 'Rename', cancelLabel: 'Keep it' },
		{ id: 'notes', component: 'ShortAnswer', question: 'Anything else?' }
	] } }));
	assert.ok(!f.components.some((c) => c.component === 'Button'), 'nested macros bring no buttons');
	assert.deepEqual(f.submit, { label: 'Submit' });
	const p = new MessageProcessor([basicCatalog as never]);
	assert.deepEqual(p.processMessagesWithErrors(f.messages), []);
	assert.equal(
		summarize(f, { trip: ['car'], rename: ['Keep it'], notes: '' }, {}),
		'Q1: How to get there? → Drive\nQ2: Rename the flag? → Keep it\nQ3: Anything else? → —'
	);
});

test('an unlabeled raw input is named generically, never by id', () => {
	const f = parseForm(JSON.stringify({ version: '1.0', createSurface: { surfaceId: 'r', dataModel: { v: 'hi' }, components: [
		{ id: 'root', component: 'Column', children: ['in_x', 'go'] },
		{ id: 'in_x', component: 'TextField', label: '', value: { '@path': '/v' } },
		{ id: 'go', component: 'Button', child: 'go_t', action: { event: { name: 'submit' } } },
		{ id: 'go_t', component: 'Text', text: 'Send' }
	] } }));
	assert.equal(summarize(f, { v: 'hi' }, {}), 'Answer 1 → hi');
});

test('PickOne has a detail field next to its options, not instead of them', () => {
	const f = parseForm(JSON.stringify({ version: '1.0', createSurface: { surfaceId: 'o', components: [
		{ id: 'root', component: 'PickOne', question: 'Which?', options: [{ id: 'a', label: 'Yes' }, { id: 'b', label: 'No' }] }
	] } }));
	const pick = f.components.find((c) => c.id === 'root__pick')!;
	assert.deepEqual((pick.options as { value: string }[]).map((o) => o.value), ['a', 'b'], 'no exclusive Other option');
	assert.deepEqual(f.toggles, [{ open: '/_ui/answers_other_open', text: '/answers_other', flag: '/_ui/answers_other_hidden' }]);
	// option only; option + detail; detail only
	assert.equal(summarize(f, { answers: ['a'], answers_other: '' }, {}), 'Q: Which? → Yes');
	assert.equal(summarize(f, { answers: ['a'], answers_other: 'also ping the team' }, {}), 'Q: Which? → Yes, also ping the team');
	assert.equal(summarize(f, { answers: [], answers_other: 'Ask later' }, {}), 'Q: Which? → Other: Ask later');
	// The reply leaves the UI state out.
	const ui = { answers_other_open: ['open'], answers_other_hidden: false };
	const msg = replyMessage(f, { surfaceId: 'o', action: 'submit', context: {}, dataModel: { answers: [], answers_other: 'x', _ui: ui } });
	assert.deepEqual(parseReply(msg)?.dataModel, { answers: [], answers_other: 'x' });
	// Opting out: no detail field.
	const g = parseForm(JSON.stringify({ version: '1.0', createSurface: { surfaceId: 'o', components: [
		{ id: 'root', component: 'PickOne', question: 'Which?', other: false, options: [{ id: 'a', label: 'A' }] }
	] } }));
	assert.equal(g.toggles.length, 0);
	assert.ok(!g.components.some((c) => c.component === 'TextField'));
});

test('a PickOne/PickMany-only form has no shared note (each question has its detail)', () => {
	const f = parseForm(JSON.stringify({ version: '1.0', createSurface: { surfaceId: 'w', components: [
		{ id: 'root', component: 'Column', children: ['a', 'b'] },
		{ id: 'a', component: 'PickOne', question: 'A?', options: [{ id: 'x', label: 'X' }] },
		{ id: 'b', component: 'PickMany', question: 'B?', options: [{ id: 'y', label: 'Y' }] }
	] } }));
	assert.ok(!f.components.some((c) => c.id === 'root__note'));
	assert.equal(f.toggles.length, 2);
});

test('a ChoiceList has one detail for the whole question, shown after its items when filled', () => {
	const f = parseForm(choiceList);
	const root = f.components.find((c) => c.id === 'root')!;
	assert.deepEqual((root.children as string[]).slice(-2), ['root__more', 'root__other']);
	const dm = { answers: { '1': ['Do'], '2': ['Skip'] }, answers_other: '' };
	assert.equal(summarize(f, dm, {}), 'Q: Which should we do?\n1. Rename → Do\n2. Test → Skip');
	assert.equal(summarize(f, { ...dm, answers_other: 'only after the release' }, {}), 'Q: Which should we do?\n1. Rename → Do\n2. Test → Skip\nDetail: only after the release');
	// other: false turns it off.
	const n = parseForm(JSON.stringify({ version: '1.0', createSurface: { surfaceId: 'c', components: [{ id: 'root', component: 'ChoiceList', question: 'Q', items: [{ id: 1, label: 'x' }], other: false }] } }));
	assert.ok(!n.components.some((x) => x.component === 'TextField'));
});

test('no form has a shared note: a multi-question form keeps each detail with its question', () => {
	const f = parseForm(JSON.stringify({ version: '1.0', createSurface: { surfaceId: 'w', components: [
		{ id: 'root', component: 'Column', children: ['a', 'b'] },
		{ id: 'a', component: 'Confirm', question: 'Rename?' },
		{ id: 'b', component: 'ChoiceList', question: 'Which?', items: [{ id: 1, label: 'x' }] }
	] } }));
	assert.deepEqual(f.components.find((c) => c.id === 'root')!.children, ['a', 'b']);
	assert.ok(!f.components.some((c) => /note/.test(c.id)));
	assert.equal(f.components.filter((c) => c.component === 'TextField').length, 2, 'one detail per question');
	assert.equal(
		summarize(f, { a: ['Yes'], a_other: '', b: { '1': ['Do'] }, b_other: 'by Friday' }, {}),
		'Q1: Rename? → Yes\nQ2: Which?\n1. x → Do\nDetail: by Friday'
	);
	const p = new MessageProcessor([basicCatalog as never]);
	assert.deepEqual(p.processMessagesWithErrors(f.messages), []);
});

test('short options are chips, long or described ones stay a list', () => {
	const mk = (options: object[]) =>
		parseForm(JSON.stringify({ version: '1.0', createSurface: { surfaceId: 's', components: [{ id: 'root', component: 'PickOne', question: 'Q', options }] } }))
			.components.find((c) => c.component === 'ChoicePicker')!;
	assert.equal(mk([{ id: 'a', label: 'Mon' }, { id: 'b', label: 'Tue' }]).displayStyle, 'chips');
	assert.equal(mk([{ id: 'a', label: 'Mon', description: 'busy' }]).displayStyle, undefined);
	assert.equal(mk([{ id: 'a', label: 'LGTM with the draft comment please' }]).displayStyle, undefined);
});

test('the chat draws the Submit of every macro form, a Confirm too', () => {
	const one = (c: object) => parseForm(JSON.stringify({ version: '1.0', createSurface: { surfaceId: 's', components: [{ id: 'root', ...c }] } }));
	assert.deepEqual(one({ component: 'PickOne', question: 'Q', options: [{ id: 'a', label: 'A' }], submitLabel: 'Send' }).submit, { label: 'Send' });
	const confirm = one({ component: 'Confirm', question: 'Ship?' });
	assert.deepEqual(confirm.submit, { label: 'Submit' });
	assert.ok(!confirm.components.some((c) => c.component === 'Button'));
});

test('questions of a multi-question form are numbered; a single one is not', () => {
	const f = parseForm(JSON.stringify({ version: '1.0', createSurface: { surfaceId: 'w', components: [
		{ id: 'root', component: 'Column', children: ['b', 'a'] },
		{ id: 'a', component: 'ShortAnswer', question: 'Second?' },
		{ id: 'b', component: 'ShortAnswer', question: 'First?' }
	] } }));
	const titles = f.components.filter((c) => c.id.endsWith('__q')).map((c) => c.text);
	assert.deepEqual(titles.sort(), ['**1\\. First?**', '**2\\. Second?**']);
	assert.equal(summarize(f, { a: 'x', b: 'y' }, {}), 'Q1: First? → y\nQ2: Second? → x');
	const one = parseForm(JSON.stringify({ version: '1.0', createSurface: { surfaceId: 's', components: [{ id: 'root', component: 'ShortAnswer', question: 'Only?' }] } }));
	assert.equal(one.components.find((c) => c.id === 'root__q')!.text, '**Only?**');
});

test('"+ Add detail" ends the row of chips, or is the last row of a list', () => {
	const mk = (options: object[]) =>
		parseForm(JSON.stringify({ version: '1.0', createSurface: { surfaceId: 's', components: [{ id: 'root', component: 'PickOne', question: 'Q', options }] } }));
	const chips = mk([{ id: 'y', label: 'Yes' }, { id: 'n', label: 'Not quite' }]);
	assert.deepEqual(chips.components.find((c) => c.id === 'root__opts')?.children, ['root__pick', 'root__more']);
	assert.deepEqual(chips.components.find((c) => c.id === 'root')?.children, ['root__q', 'root__opts', 'root__other']);
	const list = mk([{ id: 'a', label: 'LGTM with the draft comment please' }]);
	assert.deepEqual(list.components.find((c) => c.id === 'root')?.children, ['root__q', 'root__pick', 'root__more', 'root__other']);
	const p = new MessageProcessor([basicCatalog as never]);
	assert.deepEqual(p.processMessagesWithErrors(chips.messages), []);
});

test("an option's description is its label's second line", () => {
	const f = parseForm(JSON.stringify({ version: '1.0', createSurface: { surfaceId: 's', components: [
		{ id: 'root', component: 'PickMany', question: 'Q', options: [{ id: 'a', label: 'Port the widget', description: 'Answers the open question' }] }
	] } }));
	const pick = f.components.find((c) => c.id === 'root__pick')!;
	assert.equal((pick.options as { label: string }[])[0].label, 'Port the widget\nAnswers the open question');
	assert.equal(summarize(f, { answers: ['a'], answers_other: '' }, {}), 'Q: Q → Port the widget');
});

test('an updateDataModel path cannot reach the object prototype', () => {
	const mk = (path: string) => JSON.stringify([
		{ version: '1.0', createSurface: { surfaceId: 's', components: [{ id: 'root', component: 'Text', text: 'x' }] } },
		{ version: '1.0', updateDataModel: { surfaceId: 's', path, value: 'polluted' } }
	]);
	for (const path of ['/__proto__/polluted', '/constructor/prototype/polluted', '/a/__proto__/x']) {
		assert.throws(() => parseForm(mk(path)), /bad data path/, path);
	}
	assert.equal(({} as Record<string, unknown>).polluted, undefined);
	assert.deepEqual(parseForm(mk('/a/b')).dataModel, { a: { b: 'polluted' } });
});

const surface = (components: object[], extra: object = {}) =>
	JSON.stringify({ version: '1.0', createSurface: { surfaceId: 's', components, ...extra } });

test('questions written inline in children are lifted into the flat list', () => {
	// What agents often write: the macros nested in the root's children.
	const f = parseForm(surface([
		{ id: 'root', component: 'Column', children: [
			{ id: 'how', component: 'PickOne', question: 'How do you get there?', options: [{ id: 'car', label: 'Drive' }, { id: 'train', label: 'Train' }] },
			{ component: 'Confirm', question: 'Vegetarian lunch?' }
		] }
	]));
	assert.deepEqual(f.components.find((c) => c.id === 'root')!.children, ['how', 'root_2']);
	assert.deepEqual(f.submit, { label: 'Submit' });
	const p = new MessageProcessor([basicCatalog as never]);
	assert.deepEqual(p.processMessagesWithErrors(f.messages), []);
	assert.equal(
		summarize(f, { how: ['train'], how_other: '', root_2: ['Yes'], root_2_other: '' }, {}),
		'Q1: How do you get there? → Train\nQ2: Vegetarian lunch? → Yes'
	);
	assert.throws(() => parseForm(surface([{ id: 'root', component: 'Column', children: [{ id: 'root', component: 'Text', text: 'x' }] }])), /share the id/);
	assert.throws(() => parseForm(surface([{ id: 'root', component: 'Column', children: [42] }])), /not an object/);
});

test('the size caps: bytes, and components as the agent wrote them', () => {
	// A 22-item ChoiceList is one component, however much it expands to.
	const items = Array.from({ length: 22 }, (_, i) => ({ id: `file${i}`, label: `file ${i}` }));
	assert.ok(parseForm(surface([{ id: 'root', component: 'ChoiceList', question: 'Keep?', items }])).components.length > MAX_COMPONENTS);
	const many = [{ id: 'root', component: 'Column', children: Array.from({ length: MAX_COMPONENTS }, (_, i) => `t${i}`) },
		...Array.from({ length: MAX_COMPONENTS }, (_, i) => ({ id: `t${i}`, component: 'Text', text: 'x' }))];
	assert.throws(() => parseForm(surface(many)), /too many components/);
	// 16 KB in UTF-8 bytes, not characters.
	const label = 'é'.repeat(4500); // 9000 bytes, 4500 characters
	assert.throws(() => parseForm(surface([{ id: 'root', component: 'PickOne', question: label, options: [{ id: 'a', label }] }])), /too large/);
});

test('ChoiceList rows are numbered, not prefixed with item ids', () => {
	const f = parseForm(surface([{ id: 'root', component: 'ChoiceList', question: 'Q', items: [{ id: 'rename_flag', label: 'Rename the flag' }] }]));
	assert.equal(f.components.find((c) => c.id === 'root__i0_l')!.text, '1\\. Rename the flag');
	assert.equal(summarize(f, { answers: { rename_flag: ['Do'] }, answers_other: '' }, {}), 'Q: Q\n1. Rename the flag → Do');
});

test('every input is named for screen readers by its question', () => {
	const f = parseForm(surface([
		{ id: 'root', component: 'Column', children: ['a', 'b', 'c'] },
		{ id: 'a', component: 'PickOne', question: 'Which day?', options: [{ id: 'm', label: 'Mon' }] },
		{ id: 'b', component: 'Confirm', question: 'Ship it?' },
		{ id: 'c', component: 'ShortAnswer', question: 'Anything else?' }
	]));
	const label = (id: string) => (f.components.find((c) => c.id === id)!.accessibility as { label: string }).label;
	assert.equal(label('a__pick'), 'Which day?');
	assert.equal(label('b__pick'), 'Ship it?');
	assert.equal(label('c__ans'), 'Anything else?');
});

test('two questions never share a data key', () => {
	assert.throws(() => parseForm(surface([
		{ id: 'root', component: 'Column', children: ['x', 'x_other'] },
		{ id: 'x', component: 'PickOne', question: 'A?', options: [{ id: 'a', label: 'A' }] },
		{ id: 'x_other', component: 'ShortAnswer', question: 'B?' }
	])), /share the data key/);
	assert.throws(() => parseForm(surface([
		{ id: 'root', component: 'Column', children: ['_ui'] },
		{ id: '_ui', component: 'ShortAnswer', question: 'B?' }
	])), /share the data key/);
	assert.throws(() => parseForm(surface([{ id: 'root', component: 'Text', text: 'x' }], { dataModel: { _ui: {} } })), /reserved/);
});

test('List, Slider and DateTimeInput are not allowed', () => {
	for (const component of ['List', 'Slider', 'DateTimeInput'])
		assert.throws(() => parseForm(surface([{ id: 'root', component, children: [], value: 1 }])), /not allowed/, component);
});

test('findReply takes the first reply to the surface, up to the next form with that id', () => {
	const form = (id: string) => ({ kind: 'chatbot', content: '```a2ui\n{"version":"1.0","createSurface":{"surfaceId":"' + id + '"}}\n```' });
	const reply = (id: string, v: string) => ({ kind: 'operator', content: 'Q → ' + v + '\n\n```a2ui-reply\n' + JSON.stringify({ surfaceId: id, action: 'submit', context: {}, dataModel: { v } }) + '\n```' });
	const prose = { kind: 'operator', content: 'I answered in words' };
	// A (plan) answered in prose; B (plan again) submitted: A must not take B's reply.
	const t = [form('plan'), prose, form('plan'), reply('plan', 'b')];
	assert.equal(findReply(t, 0, 'plan'), null);
	assert.equal(findReply(t, 2, 'plan')?.dataModel.v, 'b');
	// Other surfaces in between don't stop the search.
	const u = [form('a'), form('b'), reply('b', 'x'), reply('a', 'y')];
	assert.equal(findReply(u, 0, 'a')?.dataModel.v, 'y');
	assert.equal(findReply(u, 1, 'b')?.dataModel.v, 'x');
});

test("the chatbot prompt's examples are forms the chat can draw", async () => {
	const { readFileSync } = await import('node:fs');
	const md = readFileSync(new URL('../../../internal/agent/chatbot/chatbot_a2ui.md', import.meta.url), 'utf8');
	const blocks = splitBlocks(md).filter((x) => x.kind === 'a2ui');
	assert.ok(blocks.length >= 2);
	for (const b of blocks) {
		const f = parseForm((b as { src: string }).src);
		const p = new MessageProcessor([basicCatalog as never]);
		assert.deepEqual(p.processMessagesWithErrors(f.messages), [], f.surfaceId);
	}
});

test('speechText reads a form as its questions and choices, not JSON', () => {
	const reply = 'Pick one.\n\n```a2ui\n' + surface([
		{ id: 'root', component: 'Column', children: ['day', 'ship'] },
		{ id: 'day', component: 'PickOne', question: 'Which day?', options: [{ id: 'm', label: 'Mon', description: 'busy' }, { id: 't', label: 'Tue' }] },
		{ id: 'ship', component: 'Confirm', question: 'Ship it?' }
	]) + '\n```\n';
	const said = speechText(reply);
	assert.ok(!said.includes('{'), said);
	assert.match(said, /Pick one\./);
	assert.match(said, /Which day\? Choices: Mon, Tue\./);
	assert.match(said, /Ship it\? Choices: Yes, No\./);
	assert.match(speechText('x\n\n```a2ui\nnot json\n```\n'), /couldn't be shown/);
});

test('form text is plain text: HTML escaped, only **bold** kept', () => {
	assert.equal(formText('**1\\. Which?**'), '<strong>1. Which?</strong>');
	assert.equal(formText('<video src=x onerror=alert(1)> [a](https://x) ![i](//h/p.png)'), '&lt;video src=x onerror=alert(1)&gt; [a](https://x) ![i](//h/p.png)');
	assert.equal(formText('**ends with a star \\***'), '<strong>ends with a star *</strong>');
	assert.equal(formText('a & b\nc'), 'a &amp; b<br>c');
});

test('children must be a list of ids', () => {
	assert.throws(() => parseForm(surface([{ id: 'root', component: 'Column', children: { path: '/items', componentId: 't' } }, { id: 't', component: 'Text', text: 'x' }])), /children must be a list of ids/);
});

test('the components form one tree under root', () => {
	assert.throws(() => parseForm(surface([{ id: 'root', component: 'Column', children: ['a'] }, { id: 'a', component: 'Column', children: ['root'] }])), /loop/);
	assert.throws(() => parseForm(surface([{ id: 'root', component: 'Column', children: ['a'] }, { id: 'a', component: 'Text', text: 'x' }, { id: 'b', component: 'Text', text: 'y' }])), /isn't under root/);
	assert.throws(() => parseForm(surface([{ id: 'root', component: 'Column', children: ['nope'] }])), /unknown component/);
	assert.throws(() => parseForm(surface([{ id: 'root', component: 'Column', children: ['a', 'a'] }, { id: 'a', component: 'Text', text: 'x' }])), /two parents/);
	// speechText survives what parseForm rejects
	assert.match(speechText('```a2ui\n' + surface([{ id: 'root', component: 'Column', children: ['root'] }]) + '\n```'), /couldn't be shown/);
});

test('component ids are rewritten to identifiers, references too', () => {
	const f = parseForm(surface([
		{ id: 'root', component: 'Column', children: ['ci-suites', '2fast'] },
		{ id: 'ci-suites', component: 'PickMany', question: 'Which suites?', options: [{ id: 'unit', label: 'Unit' }] },
		{ id: '2fast', component: 'Confirm', question: 'Fast mode?' }
	]));
	assert.deepEqual(f.components.find((c) => c.id === 'root')!.children, ['ci_suites', 'c_2fast']);
	assert.ok(f.components.every((c) => /^[A-Za-z_][A-Za-z0-9_]*$/.test(c.id)), f.components.map((c) => c.id).join());
	const p = new MessageProcessor([basicCatalog as never]);
	assert.deepEqual(p.processMessagesWithErrors(f.messages), []);
	assert.equal(summarize(f, { ci_suites: ['unit'], ci_suites_other: '', c_2fast: ['Yes'], c_2fast_other: '' }, {}), 'Q1: Which suites? → Unit\nQ2: Fast mode? → Yes');
});
