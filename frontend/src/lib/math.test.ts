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
import { readFileSync } from 'node:fs';
import ts from 'typescript';
import { Marked } from 'marked';
import {
	createMathExtension,
	createMathSlots,
	findBlockMathStart,
	findInlineMathStart,
	MATH_SLOT_ATTR,
	matchBlockMath,
	matchInlineMath,
	renderMathToHtml,
	renderPlainWithMath,
} from './math.ts';

function makeMarked(breaks = true): Marked {
	const m = new Marked({ gfm: true, breaks });
	// Mirror markdown.ts's double-tilde-only strikethrough override.
	const doubleTilde = /^~~(?=\S)([\s\S]*?\S)~~/;
	m.use(
		{
			tokenizer: {
				del(src: string) {
					const hit = doubleTilde.exec(src);
					if (!hit) return undefined;
					return {
						type: 'del',
						raw: hit[0],
						text: hit[1],
						tokens: this.lexer.inlineTokens(hit[1]),
					};
				},
			},
		},
		createMathExtension((tex, displayMode) => renderMathToHtml(tex, displayMode)),
	);
	return m;
}

function parseMd(src: string, breaks = true): string {
	return makeMarked(breaks).parse(src, { async: false }) as string;
}

// Extract all `<annotation encoding="application/x-tex">...</annotation>` payloads
// emitted by KaTeX so tests assert exact raw LaTeX preservation (no underscore
// italics, no stripped backslashes).
function annotations(html: string): string[] {
	const out: string[] = [];
	const re = /<annotation encoding="application\/x-tex">([\s\S]*?)<\/annotation>/g;
	let m: RegExpExecArray | null;
	while ((m = re.exec(html)) !== null) {
		out.push(
			m[1]
				.replace(/&amp;/g, '&')
				.replace(/&lt;/g, '<')
				.replace(/&gt;/g, '>')
				.replace(/&quot;/g, '"')
				.replace(/&#x27;/g, "'"),
		);
	}
	return out;
}

test('reported KL divergence formula renders verbatim in display mode (block and mid-line)', () => {
	const rawLatex = String.raw`\min_{\pi_S}\; D_{\text{KL}}(\pi_S \,\|\, \pi_T) \;=\; \mathbb{E}_{y \sim \pi_S}\Big[\sum_t \big(\log \pi_S(y_t) - \log \pi_T(y_t)\big)\Big]`;
	const pastedLatex = String.raw`\min_{\pi_S}; D_{\text{KL}}(\pi_S ,|, \pi_T) ;=; \mathbb{E}_{y \sim \pi_S}\Big[\sum_t \big(\log \pi_S(y_t) - \log \pi_T(y_t)\big)\Big]`;

	// Standalone block with raw LaTeX spacing commands intact (never mangled by CommonMark)
	const blockHtml = parseMd(`$$\n${rawLatex}\n$$`);
	assert.match(blockHtml, /class="katex-display"/);
	assert.doesNotMatch(blockHtml, /<em>/);
	assert.doesNotMatch(blockHtml, /katex-error/);
	assert.deepEqual(annotations(blockHtml), [rawLatex]);

	// Mid-line inside CJK/English prose (exact shape of the operator's message)
	const midlineMd = `无法渲染公式，like $$${rawLatex}$$`;
	const midlineHtml = parseMd(midlineMd);
	assert.match(midlineHtml, /class="katex-display"/);
	assert.doesNotMatch(midlineHtml, /<em>/);
	assert.doesNotMatch(midlineHtml, /<br>/);
	assert.deepEqual(annotations(midlineHtml), [rawLatex]);

	// Operator bubble (plain text + math) with the exact pasted formula
	const bubbleHtml = renderPlainWithMath(`无法渲染公式，like $$${pastedLatex}$$`);
	assert.match(bubbleHtml, /class="katex-display"/);
	assert.doesNotMatch(bubbleHtml, /katex-error/);
	assert.deepEqual(annotations(bubbleHtml), [pastedLatex]);
});

test('all standard LaTeX delimiters render: $$...$$, $...$, \\[...\\], \\(...\\), \\begin{env}', () => {
	const md = [
		'Inline dollar: $\\pi_S(y_t) + x_1$ and paren: \\(\\alpha_i + \\beta_j\\).',
		'',
		'\\[',
		'D_{\\text{KL}}(P \\| Q) = \\sum_x P(x) \\log \\frac{P(x)}{Q(x)}',
		'\\]',
		'',
		'\\begin{aligned}',
		'\\mathcal{L}(\\theta) &= \\mathbb{E}[r(x, y)] \\\\',
		'&= \\sum_t \\log \\pi_\\theta(y_t)',
		'\\end{aligned}',
	].join('\n');

	const html = parseMd(md);
	assert.doesNotMatch(html, /katex-error/);
	assert.doesNotMatch(html, /<em>/);
	const texs = annotations(html);
	assert.equal(texs.length, 4);
	assert.equal(texs[0], '\\pi_S(y_t) + x_1');
	assert.equal(texs[1], '\\alpha_i + \\beta_j');
	assert.match(texs[2], /\\frac\{P\(x\)\}\{Q\(x\)\}/);
	assert.match(texs[3], /^\\begin\{aligned\}[\s\S]*\\end\{aligned\}$/);
});

test('block math interrupts paragraphs without blank lines and without bogus <br>', () => {
	const md = [
		'The objective is:',
		'$$',
		'\\min_{\\pi_S} D_{\\text{KL}}(\\pi_S \\| \\pi_T)',
		'$$',
		'where $\\pi_S$ is the student policy.',
	].join('\n');

	const html = parseMd(md, true);
	assert.doesNotMatch(html, /<br>/);
	assert.match(html, /<p>The objective is:<\/p>\s*<span class="katex-display">/);
	assert.match(html, /<\/span>\s*<p>where <span class="katex">/);
});

test('multi-line display math with breaks:true never injects <br> inside LaTeX', () => {
	const md = [
		'$$',
		'f(x) = \\begin{cases}',
		'x^2 & x \\ge 0 \\\\',
		'-x & x < 0',
		'\\end{cases}',
		'$$',
	].join('\n');

	const html = parseMd(md, true);
	assert.doesNotMatch(html, /<br>/);
	assert.doesNotMatch(html, /katex-error/);
	assert.equal(annotations(html).length, 1);
});

test('nested same-name LaTeX environment matches outer \\end correctly', () => {
	const tex = '\\begin{bmatrix}\n\\begin{bmatrix} 1 & 0 \\\\ 0 & 1 \\end{bmatrix} & 0 \\\\\n0 & 1\n\\end{bmatrix}';
	const hit = matchBlockMath(tex);
	assert.ok(hit);
	assert.equal(hit.tex, tex);
	const html = parseMd(tex);
	assert.doesNotMatch(html, /katex-error/);
	assert.deepEqual(annotations(html), [tex]);
});

test('math inside headings, bold, lists, blockquotes, and GFM tables', () => {
	const md = [
		'## Loss $\\mathcal{L}(\\theta)$',
		'',
		'**Key term $\\pi_S(y_t)$** in prose.',
		'',
		'- Item with $a_1 + b_2$',
		'  $$',
		'  E = mc^2',
		'  $$',
		'',
		'> Quoted:',
		'> $$',
		'> \\nabla_\\theta J(\\theta) = 0',
		'> $$',
		'',
		'| Name | Formula |',
		'| --- | --- |',
		'| KL | $D_{\\text{KL}}(\\pi_S \\| \\pi_T)$ |',
	].join('\n');

	const html = parseMd(md);
	assert.doesNotMatch(html, /katex-error/);
	assert.match(html, /<h2>Loss <span class="katex">/);
	assert.match(html, /<strong>Key term <span class="katex">/);
	assert.match(html, /<blockquote>[\s\S]*class="katex-display"[\s\S]*<\/blockquote>/);
	assert.match(html, /<td><span class="katex">/);
	assert.equal(annotations(html).length, 6);
});

test('CJK text immediately adjacent to math and CJK inside \\text{...}', () => {
	const md = '损失函数$D_{\\text{KL}}(\\pi_S \\| \\pi_T)$和$$\\text{总损失} = \\mathcal{L}_1 + \\mathcal{L}_2$$结束';
	const html = parseMd(md);
	assert.doesNotMatch(html, /katex-error/);
	assert.equal(annotations(html).length, 2);
	assert.equal(annotations(html)[0], 'D_{\\text{KL}}(\\pi_S \\| \\pi_T)');
	assert.equal(annotations(html)[1], '\\text{总损失} = \\mathcal{L}_1 + \\mathcal{L}_2');
});

test('two display equations on the same line both render cleanly', () => {
	const html = parseMd('$$a + b$$ and $$c + d$$');
	assert.deepEqual(annotations(html), ['a + b', 'c + d']);
});

test('coding-agent anti-false-positives: currency, env vars, artifact paths, shell expansions', () => {
	const nonMathCases = [
		'Price is $5 to $10 today.',
		'Range is $5-$10 or $5–$10 or $5/$10.',
		'Budget ($100, $200) and ~$1.2M–$3.4M.',
		'US$5 and C$10.',
		'foo$bar$baz identifier.',
		'See $AMPLIO_ARTIFACT_DIR/plan.md and $AMPLIO_ARTIFACT_DIR/result.md.',
		'See $AMPLIO_ARTIFACT_DIR/a.md($AMPLIO_ARTIFACT_DIR/b.md).',
		'Paths: $HOME/$USER and $PATH:$GOPATH.',
		'Mixed shell vars: echo "$HOME/${USER}" and "$HOME/$(basename "$f")" and $A/${B}.',
		'Mixed currency + paren: Cost is $5-$(10).',
		'Make vars: $(dir)/$(file) and ${HOME}/${USER}.',
		'Shell positional args: a=$1\nb=$2',
		'Escaped dollars: \\$5 and \\$10.',
		'Escaped parens: \\\\(not math\\\\).',
		'Escaped link: \\[label\\](https://example.com).',
		'Escaped tags: \\[TODO\\] and \\[1\\].',
		'Spaces inside dollars: a $ b $ c.',
		'Backtick span with dollar: costs $5, run `foo$` now.',
		'In bash $$ is the PID; e.g. `echo $$ > pidfile`',
		'echo $$HOME:$$PATH',
		"grep -v '^$' f | grep 'foo$'",
		'split on "$" then join with "$"',
		"sed 's/\\(foo\\)bar/\\1/'",
		"grep 'a\\(b\\|c\\)d'",
		'r"\\[(\\d+)\\]"',
		'\\[see docs\\] and \\[optional\\]',
		'costs $5 for the\nbasic plan, or 10$',
		'Makefile: echo $$HOME:$$PATH\nIn bash $$ is the PID',
		'echo $$HOME:$$PATH and kill $$',
		'$$ is pid 0\n$$ is pid 1',
		'PIDs: $$\nand again $$ here',
		'rm -f /tmp/lock.$$; echo done.$$',
		'mkdir /tmp/run_$$ && cd /tmp/run_$$',
		'mv log.$$ log_old.$$',
		'In bash $$ is the PID; kill $$',
		'echo $$; kill $$',
		'echo $$ > /tmp/pid_file\nkill $$',
		"re.compile(r'\\(\\d+\\)')",
		"Regex '\\[a-z\\]+' matches",
		'Inline code: `$x + y$` and `$$a + b$$` and `\\(z\\)` and `\\[w\\]`.',
		'```latex\n$$\n\\min_x f(x)\n$$\n```',
	];

	for (const input of nonMathCases) {
		const mdHtml = parseMd(input);
		assert.equal(
			annotations(mdHtml).length,
			0,
			`markdown unexpectedly rendered math for: ${JSON.stringify(input)} -> ${mdHtml}`,
		);
	}

	// Verify the code span after mid-line bash `$$` stays intact as `<code>`.
	assert.match(
		parseMd('In bash $$ is the PID; e.g. `echo $$ > pidfile`'),
		/<code>echo \$\$ &gt; pidfile<\/code>/,
	);

	// CommonMark 4-space AND tab-indented code blocks stay code in Markdown (not math).
	assert.equal(annotations(parseMd('    $$\n    indented code block\n    $$')).length, 0);
	assert.equal(annotations(parseMd('\t$$\n\tx^2\n\t$$')).length, 0);
	assert.equal(annotations(parseMd('  \t$$\n  \tx^2\n  \t$$')).length, 0);

	// Same non-math strings must also stay untouched in operator bubbles.
	for (const input of nonMathCases) {
		const plainHtml = renderPlainWithMath(input);
		assert.equal(
			annotations(plainHtml).length,
			0,
			`plain renderer unexpectedly rendered math for: ${JSON.stringify(input)} -> ${plainHtml}`,
		);
	}
});

test('currency or env vars followed by real inline math on the SAME line still renders the real math', () => {
	const cases: [string, string[]][] = [
		['Price is $5 and $x + y$', ['x + y']],
		['Cost is $5-$10, where $\\alpha = 0.5$', ['\\alpha = 0.5']],
		['See $AMPLIO_ARTIFACT_DIR/a.md with $D_{\\text{KL}}(\\pi_S \\| \\pi_T)$', ['D_{\\text{KL}}(\\pi_S \\| \\pi_T)']],
		['Paths $HOME/$USER and $z_t$', ['z_t']],
		['Make $(a)/$(b) and $(x + y)^2$', ['(x + y)^2']],
		['Cost is $5—$(x+y)$', ['(x+y)']],
		['Escaped dollar inside math: $x = \\$5$', ['x = \\$5']],
		['Escaped dollar before inline math: \\$$x$', ['x']],
		['LaTeX newline right before close: $a \\\\$', ['a \\\\']],
		["Derivative prime inside math: $f'$ and $f''(x) = 0$", ["f'", "f''(x) = 0"]],
		["Quoted regex followed by real math: grep -v '^$' f | grep 'foo$' and $x^2$", ['x^2']],
		['Escaped grave accent inside mid-line display math: $$\\`{a}$$', ['\\`{a}']],
		['Single-letter bracket display math: \\[x\\]', ['x']],
		['Multi-line inline paren math: \\(a +\nb\\)', ['a +\nb']],
		['Opening delimiter ending a prose line: $$\n\\min_x f(x)\n$$', ['\\min_x f(x)']],
		['Spaced mid-line display math: $$ E = mc^2 $$ and $$x$$', ['E = mc^2', 'x']],
	];

	for (const [input, want] of cases) {
		assert.deepEqual(annotations(parseMd(input)), want, `markdown failed for: ${input}`);
		assert.deepEqual(annotations(renderPlainWithMath(input)), want, `plain failed for: ${input}`);
	}
});

test('streaming unclosed delimiters and invalid LaTeX degrade gracefully without throwing', () => {
	// Unclosed mid-stream expressions must not swallow subsequent paragraphs or throw.
	const unclosed = [
		'Computing:\n$$\n\\min_{\\pi_S} D_{\\text{KL}}',
		'where $x_t + ',
		'Next: \\[\\sum_{i=1}^n',
		'Inline \\(\\alpha + ',
		'Unclosed \\begin{align} a &= b',
	];
	for (const input of unclosed) {
		assert.doesNotThrow(() => parseMd(input));
		assert.doesNotThrow(() => renderPlainWithMath(input));
		assert.equal(annotations(parseMd(input)).length, 0);
	}

	// Unclosed $$ on paragraph 1 must not swallow $$ in paragraph 2.
	const twoParas = 'Unclosed $$\n\nNext paragraph has $$a + b$$';
	assert.deepEqual(annotations(parseMd(twoParas)), ['a + b']);

	// Trailing backslash before blank line must not bypass the blank-line guard.
	assert.equal(annotations(parseMd('$$a\\\n\nb$$')).length, 0);
	assert.equal(annotations(parseMd('$a\\\n\nb$')).length, 0);
	assert.equal(annotations(parseMd('\\[a\\\n\nb\\]')).length, 0);

	// Unclosed \begin{align} must stop at blank lines and never swallow later prose or fences.
	const unclosedEnv = '\\begin{align} a &= b\n\nSome text\n```tex\n\\end{align}\n```';
	const unclosedEnvHtml = parseMd(unclosedEnv);
	assert.equal(annotations(unclosedEnvHtml).length, 0);
	assert.match(unclosedEnvHtml, /<p>Some text<\/p>/);
	assert.match(unclosedEnvHtml, /<code class="language-tex">\\end\{align\}/);

	// Unknown command renders inline in errorColor rather than throwing; hard
	// syntax errors emit a .katex-error span rather than throwing.
	const unknownCmd = parseMd('$$\\nonexistentCommand{1}$$');
	assert.match(unknownCmd, /color:var\(--err\)/);
	const syntaxErr = parseMd('$$\\frac{1}$$');
	assert.match(syntaxErr, /katex-error/);
});

test('security: untrusted LaTeX and HTML payloads produce no executable XSS and survive macro bombs', () => {
	// trust: false rejects \href / \url / \htmlClass / \htmlStyle (only the
	// inert MathML <annotation> keeps the raw TeX string; no <a> or href attr).
	const hrefHtml = renderMathToHtml('\\href{javascript:alert(1)}{click}', false);
	assert.doesNotMatch(hrefHtml, /<a\b/i);
	assert.doesNotMatch(hrefHtml, /\bhref\s*=/i);
	assert.doesNotMatch(hrefHtml.replace(/<annotation[\s\S]*?<\/annotation>/g, ''), /javascript:/i);

	const htmlClassHtml = renderMathToHtml('\\htmlClass{evil}{x}', false);
	assert.doesNotMatch(htmlClassHtml, /class="evil"/);

	// HTML tags inside math are rendered as literal symbols, never live DOM tags.
	const tagInMath = parseMd('$a <script>alert(1)</script> b$');
	assert.doesNotMatch(tagInMath, /<script>/i);

	// Operator plain renderer escapes all raw HTML outside math.
	const xssPlain = renderPlainWithMath('<img src=x onerror=alert(1)> and $x + y$');
	assert.doesNotMatch(xssPlain, /<img\b/i);
	assert.match(xssPlain, /&lt;img src=x onerror=alert\(1\)&gt;/);
	assert.deepEqual(annotations(xssPlain), ['x + y']);

	// Macro expansion bomb terminates cleanly (bounded by maxExpand).
	const bomb = renderMathToHtml('\\def\\a{\\a\\a}\\a', true);
	assert.match(bomb, /katex-error|math-error/);

	// maxSize: 10 caps user-specified dimensions (\raisebox/\rule) to 10em in the
	// rendered HTML so prompt-injected LaTeX cannot offset boxes far outside its container.
	const oversized = renderMathToHtml('\\raisebox{50em}{x}\\rule{50em}{50em}', false);
	const visualHtml = oversized.slice(oversized.indexOf('class="katex-html"'));
	assert.match(visualHtml, /10em/);
	assert.doesNotMatch(visualHtml, /50em/);
});

test('renderPlainWithMath preserves plain text whitespace, code blocks, and avoids double newlines around display math', () => {
	// Plain text without math is strictly escaped with identical whitespace.
	assert.equal(renderPlainWithMath('a < b & c\n  indented'), 'a &lt; b &amp; c\n  indented');

	// Standalone display block consumes single adjacent newline cleanly.
	const stacked = renderPlainWithMath('Before\n$$\nx^2\n$$\nAfter');
	assert.match(stacked, /^Before<span class="katex-display">[\s\S]*<\/span>After$/);

	// Triple-backtick inline span on one line does not swallow math on next line.
	const inlineTicks = renderPlainWithMath('```foo```\n$$x^2$$');
	assert.deepEqual(annotations(inlineTicks), ['x^2']);

	// Backslash before math: `\\$x$` renders escaped `\\` + math `x`, while `\$x$` stays literal.
	assert.deepEqual(annotations(renderPlainWithMath('\\\\$x$')), ['x']);
	assert.deepEqual(annotations(renderPlainWithMath('\\$x$')), []);

	// Tilde fences (`~~~`), nested/longer fences (`~~~~`), and unclosed fences stay verbatim.
	const tildeFence = renderPlainWithMath('~~~tex\n$$x^2$$\n$y$\n~~~\nAfter $z$');
	assert.deepEqual(annotations(tildeFence), ['z']);
	const longTildeFence = renderPlainWithMath('~~~~\n$$x^2$$\n~~~\n$$a^2$$\n~~~~\nAfter $w$');
	assert.deepEqual(annotations(longTildeFence), ['w']);
	assert.deepEqual(annotations(renderPlainWithMath('```\n$$x^2$$\n$y$')), []);
	assert.deepEqual(annotations(renderPlainWithMath('~~~\n$$x^2$$\n$y$')), []);
});

test('image alt text containing math emits raw source rather than placeholder or KaTeX HTML', () => {
	const m = new Marked({ gfm: true, breaks: true });
	const slots: string[] = [];
	m.use(
		createMathExtension((tex, _displayMode, block) => {
			slots.push(tex);
			return block ? `<div data-math-slot="s:${slots.length - 1}"></div>` : `<span data-math-slot="s:${slots.length - 1}"></span>`;
		}),
	);
	const html = m.parse('![plot of $D_{\\text{KL}}$](plot.png "title") and $x_t$', { async: false }) as string;
	assert.match(html, /<img src="plot\.png" alt="plot of \$D_\{\\text\{KL\}\}\$" title="title">/);
	assert.doesNotMatch(html, /alt="[^"]*data-math-slot/);
	assert.deepEqual(slots, ['x_t']);
});

test('additional KaTeX 0.19.1 MATH_ENVS render cleanly standalone', () => {
	const envs = [
		'\\begin{array}{cc} 1 & 2 \\\\ 3 & 4 \\end{array}',
		'\\begin{darray}{cc} \\frac{1}{2} & x \\end{darray}',
		'\\begin{smallmatrix} a & b \\\\ c & d \\end{smallmatrix}',
		'\\begin{drcases} a & b \\\\ c & d \\end{drcases}',
		'\\begin{pmatrix*}[r] -1 & 2 \\\\ 3 & -4 \\end{pmatrix*}',
		'\\begin{bmatrix*}[l] a & b \\\\ c & d \\end{bmatrix*}',
		'\\begin{matrix*}[r] -1 & 2 \\end{matrix*}',
		'\\begin{Bmatrix*}[r] -1 & 2 \\end{Bmatrix*}',
		'\\begin{vmatrix*}[r] -1 & 2 \\end{vmatrix*}',
		'\\begin{Vmatrix*}[r] -1 & 2 \\end{Vmatrix*}',
	];
	for (const tex of envs) {
		const html = parseMd(tex);
		assert.doesNotMatch(html, /katex-error/, `KaTeX error for ${tex}`);
		assert.deepEqual(annotations(html), [tex], `failed standalone env: ${tex}`);
	}
});

test('closer searches stop at the paragraph end and reuse answers only where they hold', () => {
	const cases: [string, string[]][] = [
		['see \\( x\nsee \\( y\n\n\\(z\\) and \\(w\\)', ['z', 'w']],
		['a \\[b\\](x) and \\[c^2\\] and \\[d^2\\]', ['c^2', 'd^2']],
		['intro\n\\[ x\n\nintro\n\\[ y\n\nlast\n\\[z^2\\]', ['z^2']],
	];
	for (const [input, want] of cases) {
		assert.deepEqual(annotations(parseMd(input)), want, `markdown failed for: ${input}`);
		assert.deepEqual(annotations(renderPlainWithMath(input)), want, `plain failed for: ${input}`);
	}
});

// Each input took seconds when every unclosed opener rescanned to the end of its
// paragraph (or past it to a distant closer), and every rejected `$` on a long
// line re-read the whole text run before it; one pass takes tens of
// milliseconds, so the budget catches a regression with room to spare.
test('unclosed openers and rejected dollars cost one pass, not one each', () => {
	const n = 20000;
	const start = performance.now();
	renderPlainWithMath('see \\( x\n'.repeat(n) + '\n\\(a\\)');
	renderPlainWithMath('intro\n\\[ x\n\n'.repeat(4 * n) + '\\]');
	parseMd('see \\begin{align} x\n'.repeat(2 * n) + '\n\\begin{align}a\\end{align}');
	parseMd('$5 or $6, '.repeat(2 * n));
	const ms = performance.now() - start;
	assert.ok(ms < 3000, `took ${Math.round(ms)} ms`);
});

test('createMathSlots replaces only same-nonce placeholders and leaves forged slots inert', () => {
	const session = createMathSlots('test-nonce');
	const inlineSlot = session.emit('x^2', false, false);
	const blockSlot = session.emit('\\sum_i a_i', true, true);
	assert.equal(inlineSlot, `<span ${MATH_SLOT_ATTR}="test-nonce:0"></span>`);
	assert.equal(blockSlot, `<div ${MATH_SLOT_ATTR}="test-nonce:1"></div>`);

	const forgedOther = `<span ${MATH_SLOT_ATTR}="forged:0"></span>`;
	const forgedOob = `<div ${MATH_SLOT_ATTR}="test-nonce:99"></div>`;
	const html = `${forgedOther} ${inlineSlot} ${blockSlot} ${forgedOob}`;
	const out = session.substitute(html);

	assert.deepEqual(annotations(out), ['x^2', '\\sum_i a_i']);
	assert.ok(out.includes(forgedOther), 'forged wrong-nonce slot must remain untouched');
	assert.ok(out.includes(forgedOob), 'out-of-bounds same-nonce slot must remain untouched');
	// If a sanitizer strips data-math-slot, substitution does not inject anything.
	assert.equal(session.substitute('<span></span>'), '<span></span>');
});

// Load markdown.ts in Node (mirroring testing/runes.ts) with an ADD_ATTR-enforcing
// DOMPurify stub so tests exercise the real `renderMarkdown` + `PURIFY_OPTS`
// allow-list + slot substitution pipeline end-to-end.
async function loadMarkdownModule(): Promise<typeof import('./markdown.ts')> {
	const mdUrl = new URL('./markdown.ts', import.meta.url);
	const source = readFileSync(mdUrl, 'utf8');
	const { outputText } = ts.transpileModule(source, {
		compilerOptions: { module: ts.ModuleKind.ESNext, target: ts.ScriptTarget.ES2022 },
	});
	const dataMod = (js: string) => `data:text/javascript;base64,${Buffer.from(js).toString('base64')}`;
	// Stub DOMPurify: strip <script> blocks and strip every `data-*` attribute
	// NOT explicitly listed in `opts.ADD_ATTR` (matching DOMPurify's default
	// allowlist behavior so dropping `'data-math-slot'` from PURIFY_OPTS breaks math).
	const dompurifyStub = dataMod(`
		export default {
			addHook() {},
			sanitize(html, opts) {
				const allowed = new Set((opts && opts.ADD_ATTR) || []);
				return html
					.replace(/<script[\\s\\S]*?<\\/script>/gi, '')
					.replace(/\\s+(data-[a-z0-9-]+)(?:="[^"]*")?/gi, (m, attr) =>
						allowed.has(attr.toLowerCase()) ? m : ''
					);
			},
		};
	`);
	const apiStub = dataMod(`
		export function artifactRawUrl(runId, path) { return '/raw/' + runId + '/' + path; }
	`);
	const internalStub = dataMod(`
		export function linkifyShortlinks(html) { return html; }
	`);
	const linked = outputText.replace(
		/^((?:import|export)\b[^;\n]*?\bfrom\s+|import\s+)(['"])([^'"]+)\2/gm,
		(_m, kw: string, q: string, spec: string) => {
			if (spec === 'dompurify') return `${kw}${q}${dompurifyStub}${q}`;
			if (spec === '#lib/api.ts') return `${kw}${q}${apiStub}${q}`;
			if (spec === '#lib/internal/index.ts') return `${kw}${q}${internalStub}${q}`;
			const resolved = spec.startsWith('.')
				? new URL(spec, mdUrl).href
				: import.meta.resolve(spec);
			return `${kw}${q}${resolved}${q}`;
		},
	);
	return import(dataMod(linked));
}

test('markdown.ts renderMarkdown pins PURIFY_OPTS data-math-slot, substitutes math, and keeps forged slots inert', async () => {
	const { PURIFY_OPTS, renderMarkdown } = await loadMarkdownModule();
	assert.ok(
		PURIFY_OPTS.ADD_ATTR.includes(MATH_SLOT_ATTR),
		'PURIFY_OPTS.ADD_ATTR must include data-math-slot',
	);

	// End-to-end: inline + block math survive ADD_ATTR-enforcing DOMPurify and render.
	const forged = '<span data-math-slot="forged-nonce:0"></span>';
	const md = [
		`Forged ${forged} and real $x_1 + y_2$ with $AMPLIO_ARTIFACT_DIR/plan.md.`,
		'',
		'$$',
		'\\sum_{i=1}^n a_i',
		'$$',
	].join('\n');
	const html = renderMarkdown(md, { linkifyArtifacts: true });

	assert.deepEqual(annotations(html), ['x_1 + y_2', '\\sum_{i=1}^n a_i']);
	assert.ok(html.includes(forged), 'forged data-math-slot in untrusted input must stay inert');
	assert.match(html, /class="artifact-pill" data-artifact-path="plan\.md"/);
	assert.doesNotMatch(html, /<script>/i);
});

test('start helpers skip non-math quickly, stop block scans at blank lines, and reject mid-line block starts', () => {
	assert.equal(findBlockMathStart('hello $$a+b$$ world'), undefined);
	assert.equal(findBlockMathStart('$$a+b$$'), undefined);
	assert.equal(findBlockMathStart('intro\n$$\na+b\n$$'), 6);
	assert.equal(findBlockMathStart('\n$$\na+b\n$$'), 1);
	assert.equal(findBlockMathStart('para1\n\n$$\na+b\n$$'), undefined);
	assert.equal(findBlockMathStart('para1\nline2\n\n$$\na+b\n$$'), undefined);
	assert.equal(findInlineMathStart('US$5 and \\$10 and \\\\(x\\\\)'), undefined);
	assert.equal(findInlineMathStart("sed 's/\\(foo\\)bar/\\1/'"), undefined);
	assert.equal(matchInlineMath('$a+b$', 'x'), null);
	assert.ok(matchInlineMath('$a+b$', '式'));

	// 1-char prefixes must not trick marked's startBlock(e.slice(1)) into
	// splitting mid-line delimiters or bypassing backslash/prefix guards.
	assert.equal(annotations(parseMd('\\$$x$$')).length, 0);
	assert.equal(annotations(parseMd('x\\[E = mc^2\\]')).length, 0);
	const oneCharMidline = parseMd('a $$x^2$$');
	assert.match(oneCharMidline, /^<p>a <span class="katex-display">/);
	assert.deepEqual(annotations(oneCharMidline), ['x^2']);
});
