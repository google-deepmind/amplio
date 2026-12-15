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

// LaTeX math tokenization and KaTeX rendering for Amplio's markdown and plain
// chat surfaces. Kept browser-DOM-free so it runs directly under `node --test`
// without a DOM polyfill.

import katex from 'katex';
import { Renderer, type MarkedExtension, type Token, type Tokens } from 'marked';

// Top-level LaTeX math environments KaTeX natively renders in display mode.
// Matches all environments defined in KaTeX 0.19.1 (omits environments KaTeX
// does not implement such as multline/eqnarray).
const MATH_ENVS = new Set([
	'equation',
	'equation*',
	'align',
	'align*',
	'aligned',
	'gather',
	'gather*',
	'gathered',
	'alignat',
	'alignat*',
	'alignedat',
	'split',
	'cases',
	'dcases',
	'rcases',
	'drcases',
	'array',
	'darray',
	'subarray',
	'smallmatrix',
	'matrix',
	'pmatrix',
	'bmatrix',
	'Bmatrix',
	'vmatrix',
	'Vmatrix',
	'matrix*',
	'pmatrix*',
	'bmatrix*',
	'Bmatrix*',
	'vmatrix*',
	'Vmatrix*',
	'CD',
]);

// Bounded FIFO cache for KaTeX output so live-streaming a long math-heavy
// message doesn't re-parse earlier completed formulas on every token chunk.
const CACHE_MAX = 256;
const mathCache = new Map<string, string>();

const HTML_ESC: Record<string, string> = {
	'&': '&amp;',
	'<': '&lt;',
	'>': '&gt;',
	'"': '&quot;',
	"'": '&#39;',
};

function escapeHtml(s: string): string {
	return s.replace(/[&<>"']/g, (c) => HTML_ESC[c]!);
}

// renderMathToHtml compiles a single LaTeX expression via KaTeX with untrusted-
// input hardening (trust: false blocks \href/\url/\htmlClass/\htmlStyle;
// maxSize: 10 caps positive user sizes like \raisebox{50em} or \rule at 10em,
// but negative ones like \kern{-50em} or \raisebox{-50em} pass through, so it
// is `contain: paint` on message bodies that keeps output inside its message;
// maxExpand: 1000 pins KaTeX's default macro-expansion bound; strict: false
// silences harmless CJK Unicode warnings inside \text{...}). Never throws.
export function renderMathToHtml(tex: string, displayMode: boolean): string {
	const key = `${displayMode ? 'D' : 'I'}:${tex}`;
	const cached = mathCache.get(key);
	if (cached !== undefined) return cached;

	let html: string;
	try {
		html = katex.renderToString(tex, {
			displayMode,
			throwOnError: false,
			strict: false,
			trust: false,
			maxSize: 10,
			maxExpand: 1000,
			errorColor: 'var(--err)',
		});
	} catch {
		html = `<code class="math-error">${escapeHtml(tex)}</code>`;
	}

	if (mathCache.size >= CACHE_MAX) {
		const oldest = mathCache.keys().next().value;
		if (oldest !== undefined) mathCache.delete(oldest);
	}
	mathCache.set(key, html);
	return html;
}

export const MATH_SLOT_ATTR = 'data-math-slot';
const MATH_SLOT_RE = /<(?:span|div)\s+data-math-slot="([^"]+)"\s*><\/(?:span|div)>/g;

export interface MathSlot {
	tex: string;
	displayMode: boolean;
}

export interface MathSlotSession {
	readonly nonce: string;
	readonly size: number;
	emit(tex: string, displayMode: boolean, block: boolean): string;
	substitute(html: string): string;
}

let mathSlotSeq = 0;

// Per-render math placeholder session: `emit` returns an empty inert element
// carrying a per-call nonce so `DOMPurify` and linkifiers run before KaTeX HTML
// is inserted, and `substitute` replaces ONLY slots matching this session's
// exact nonce (forged `data-math-slot` elements in untrusted input stay inert).
export function createMathSlots(nonce?: string): MathSlotSession {
	const idPrefix =
		nonce ?? `${(++mathSlotSeq).toString(36)}-${Math.random().toString(36).slice(2, 10)}`;
	const slots: MathSlot[] = [];
	return {
		get nonce() {
			return idPrefix;
		},
		get size() {
			return slots.length;
		},
		emit(tex: string, displayMode: boolean, block: boolean): string {
			const id = `${idPrefix}:${slots.length}`;
			slots.push({ tex, displayMode });
			return block
				? `<div ${MATH_SLOT_ATTR}="${id}"></div>`
				: `<span ${MATH_SLOT_ATTR}="${id}"></span>`;
		},
		substitute(html: string): string {
			if (slots.length === 0) return html;
			const prefix = `${idPrefix}:`;
			return html.replace(MATH_SLOT_RE, (full, id: string) => {
				if (!id.startsWith(prefix)) return full;
				const idx = Number(id.slice(prefix.length));
				const slot = slots[idx];
				return slot ? renderMathToHtml(slot.tex, slot.displayMode) : full;
			});
		},
	};
}

export interface MathMatch {
	raw: string;
	tex: string;
	displayMode: boolean;
}

interface DocHints {
	hasDoubleDollar: boolean;
	hasSingleDollar: boolean;
	hasBracketClose: boolean;
	hasParenClose: boolean;
	hasEnvClose: boolean;
	anyBlock: boolean;
	anyInline: boolean;
}

const ALL_HINTS: DocHints = {
	hasDoubleDollar: true,
	hasSingleDollar: true,
	hasBracketClose: true,
	hasParenClose: true,
	hasEnvClose: true,
	anyBlock: true,
	anyInline: true,
};

function scanDocHints(md: string): DocHints {
	const firstDollar = md.indexOf('$');
	const hasSingleDollar = firstDollar >= 0 && md.indexOf('$', firstDollar + 1) >= 0;
	const firstDD = hasSingleDollar ? md.indexOf('$$', firstDollar) : -1;
	const hasDoubleDollar = firstDD >= 0 && md.indexOf('$$', firstDD + 2) >= 0;
	const hasBracketClose = md.includes('\\]') && md.includes('\\[');
	const hasParenClose = md.includes('\\)') && md.includes('\\(');
	const hasEnvClose = md.includes('\\end{') && md.includes('\\begin{');
	return {
		hasDoubleDollar,
		hasSingleDollar,
		hasBracketClose,
		hasParenClose,
		hasEnvClose,
		anyBlock: hasDoubleDollar || hasBracketClose || hasEnvClose,
		anyInline:
			hasDoubleDollar || hasSingleDollar || hasBracketClose || hasParenClose || hasEnvClose,
	};
}

function isAsciiAlnum(ch: string | undefined): boolean {
	if (!ch) return false;
	const c = ch.charCodeAt(0);
	return (c >= 48 && c <= 57) || (c >= 65 && c <= 90) || (c >= 97 && c <= 122);
}

// Reject `\(` / `\[` immediately following a letter, digit, or `/` so sed/grep
// regex groups like `sed 's/\(foo\)bar/\1/'` and `grep 'a\(b\|c\)d'` stay text.
function isBackslashDelimForbiddenPrev(ch: string | undefined): boolean {
	return isAsciiAlnum(ch) || ch === '/';
}

// True for a `\[`/`\(` pair inside a quoted regex such as `r"\[(\d+)\]"`,
// `'\[a-z\]+'` or `r'\(\d+\)'`: the quote before the opener recurs after the
// closer, before any whitespace.
function isQuotedRegex(src: string, after: number, prevChar: string | undefined): boolean {
	if (prevChar !== '"' && prevChar !== "'") return false;
	for (let i = after; i < src.length && !isWhitespace(src[i]); i++) {
		if (src[i] === prevChar) return true;
	}
	return false;
}

function isInlineCloseForbiddenNext(ch: string | undefined): boolean {
	if (!ch) return false;
	// Also forbid `{` and `(` so mixed shell/Make expansions like `$HOME/${USER}`,
	// `$HOME/$(cmd)`, `echo $$HOME:$$PATH`, or `$5—$(x+y)$` never treat the
	// second `$`/`$$` as closing math.
	return isAsciiAlnum(ch) || ch === '_' || ch === '$' || ch === '{' || ch === '(';
}

function isWhitespace(ch: string | undefined): boolean {
	return ch === ' ' || ch === '\t' || ch === '\n' || ch === '\r';
}

// True when src[nlIdx] starts a blank line (\n followed by optional horizontal
// spaces and another \n). TeX forbids \par inside math, and bounding scans at
// blank lines prevents an unclosed mid-stream delimiter from swallowing later
// paragraphs.
function isBlankLineBreak(src: string, nlIdx: number): boolean {
	let j = nlIdx + 1;
	if (src[nlIdx] === '\r' && src[j] === '\n') j++;
	while (j < src.length && (src[j] === ' ' || src[j] === '\t')) j++;
	return j < src.length && (src[j] === '\n' || src[j] === '\r');
}

// True when an odd run of backslashes precedes src[at].
function isEscaped(src: string, at: number): boolean {
	let bs = 0;
	while (at - 1 - bs >= 0 && src[at - 1 - bs] === '\\') bs++;
	return bs % 2 === 1;
}

// Forward searches over one source string, memoized so that many unclosed
// openers in a paragraph cost O(n) in total instead of each rescanning to the
// paragraph end. Answers are cached as distances from the string's end, which
// stay valid for every suffix of it: `src.slice(i)` here, and the shrinking
// `src` marked passes to a tokenizer within one inline run. A cached answer
// also answers any later query starting between the earlier one and it.
class SourceScan {
	// key -> [query start, answer (a match, or the search bound when none), matched],
	// with both positions measured from the end of the string.
	private readonly spans = new Map<string, [number, number, boolean]>();

	private cached(key: string, src: string, from: number, search: () => [number, boolean]): number {
		const fromEnd = src.length - from;
		const span = this.spans.get(key);
		if (span && fromEnd <= span[0] && fromEnd >= span[1]) {
			return span[2] ? src.length - span[1] : -1;
		}
		const [at, matched] = search();
		this.spans.set(key, [fromEnd, src.length - at, matched]);
		return matched ? at : -1;
	}

	// Index of the first blank line break at or after `from`, or src.length.
	paragraphEnd(src: string, from: number): number {
		return this.cached('para', src, from, () => {
			let nl = src.indexOf('\n', from);
			while (nl >= 0 && !isBlankLineBreak(src, nl)) nl = src.indexOf('\n', nl + 1);
			return [nl < 0 ? src.length : nl, true];
		});
	}

	// Index of the first line break at or after `from`, or src.length.
	lineEnd(src: string, from: number): number {
		return this.cached('line', src, from, () => {
			const nl = src.indexOf('\n', from);
			return [nl < 0 ? src.length : nl, true];
		});
	}

	// Index of the first `needle` at or after `from` that ends before the
	// paragraph end (the line end with `line`), or -1. Unless `raw`, it skips an
	// occurrence escaped by an odd run of backslashes, so `\\]` (a LaTeX line
	// break, then `]`) does not close `\[` while `\\\]` does.
	closer(src: string, from: number, needle: string, { line = false, raw = false } = {}): number {
		const end = line ? this.lineEnd(src, from) : this.paragraphEnd(src, from);
		return this.cached(`${line ? 'l' : 'p'}${raw ? 'r' : 'e'}${needle}`, src, from, () => {
			// Search a view cut at `end` so a distant match past it is never scanned for.
			const view = src.slice(0, end);
			for (let at = view.indexOf(needle, from); at >= 0; at = view.indexOf(needle, at + 1)) {
				if (raw || !isEscaped(src, at)) return [at, true];
			}
			return [end, false];
		});
	}
}

function hasUnescapedBacktick(src: string, from: number, to: number): boolean {
	let p = from;
	while (p < to) {
		const bt = src.indexOf('`', p);
		if (bt < 0 || bt >= to) return false;
		let bs = 0;
		while (bt - 1 - bs >= from && src[bt - 1 - bs] === '\\') bs++;
		if (bs % 2 === 0) return true;
		p = bt + 1;
	}
	return false;
}

// Match a top-level `\begin{ENV}...\end{ENV}` at index 0, handling nested
// occurrences of the same environment name. Aborts on blank lines (TeX forbids
// `\par` inside math environments) so an unclosed `\begin{align}` during
// streaming cannot swallow later paragraphs/fences or cause O(N²) rescanning.
function matchEnvironmentAt(src: string, scan: SourceScan): { end: number; tex: string } | null {
	const open = /^\\begin\{([A-Za-z]+\*?)\}/.exec(src);
	if (!open || !MATH_ENVS.has(open[1])) return null;
	const env = open[1];
	const openTag = `\\begin{${env}}`;
	const closeTag = `\\end{${env}}`;
	if (scan.closer(src, open[0].length, closeTag, { raw: true }) < 0) return null;
	let depth = 1;
	for (let i = open[0].length; i < src.length; i++) {
		const ch = src[i];
		if ((ch === '\n' || ch === '\r') && isBlankLineBreak(src, i)) {
			return null;
		}
		if (ch === '\\') {
			if (src.startsWith(openTag, i)) {
				depth++;
				i += openTag.length - 1;
				continue;
			}
			if (src.startsWith(closeTag, i)) {
				depth--;
				if (depth === 0) {
					const end = i + closeTag.length;
					return { end, tex: src.slice(0, end) };
				}
				i += closeTag.length - 1;
				continue;
			}
			const next = src[i + 1];
			if (next !== undefined && next !== '\n' && next !== '\r') i++;
		}
	}
	return null;
}

// Consume optional trailing horizontal spaces + a single line break (or EOF).
// Returns the index after the line end, or -1 if non-whitespace trails on the
// same line (meaning this isn't a standalone block).
function matchBlockLineEnd(src: string, from: number): number {
	let i = from;
	while (i < src.length && (src[i] === ' ' || src[i] === '\t')) i++;
	if (i === src.length) return i;
	if (src[i] === '\r' && src[i + 1] === '\n') return i + 2;
	if (src[i] === '\n') return i + 1;
	return -1;
}

// True when the `$$` at `at` is alone on its line, spaces and tabs aside.
function standsAlone(src: string, at: number): boolean {
	let i = at;
	while (i > 0 && (src[i - 1] === ' ' || src[i - 1] === '\t')) i--;
	return src[i - 1] === '\n' && matchBlockLineEnd(src, at + 2) >= 0;
}

// Avoid treating escaped plain-text bracketed tags/notes like `\[1\]`,
// `\[TODO\]`, `\[see docs\]`, or `\[optional\]` as display math (while keeping
// single-letter variables like `\[x\]` and any expression with math symbols).
function isPlainBracketTag(body: string): boolean {
	if (body.includes('\n')) return false;
	return /^(?:\d+|[A-Z]{2,}[A-Z0-9_-]*|[A-Za-z]{2,}(?:[ \t]+[A-Za-z0-9]+)*)$/.test(body);
}

// Match standalone block math starting at index 0 (after 0..3 leading spaces):
//   - `$$ ... $$` (single- or multi-line, ending the line)
//   - `\[ ... \]` (single- or multi-line, ending the line)
//   - `\begin{ENV} ... \end{ENV}` (ending the line)
export function matchBlockMath(
	src: string,
	hints: DocHints = ALL_HINTS,
	scan = new SourceScan(),
): MathMatch | null {
	// Per CommonMark §2.2/§4.4, 4+ spaces or ANY leading tab begins an indented
	// code block — consuming at most 3 spaces leaves a 4th space or tab at
	// `rest[0]`, so none of the openers below match.
	let indent = 0;
	while (indent < 3 && src[indent] === ' ') indent++;

	const rest = src.slice(indent);
	if (hints.hasDoubleDollar && rest.startsWith('$$')) {
		const close = scan.closer(rest, 2, '$$');
		if (close < 0) return null;
		const tex = rest.slice(2, close).trim();
		if (!tex) return null;
		const end = matchBlockLineEnd(rest, close + 2);
		if (end < 0) return null;
		return { raw: src.slice(0, indent + end), tex, displayMode: true };
	}

	if (hints.hasBracketClose && rest.startsWith('\\[')) {
		const close = scan.closer(rest, 2, '\\]');
		if (close < 0) return null;
		const tex = rest.slice(2, close).trim();
		if (!tex || isPlainBracketTag(tex)) return null;
		const end = matchBlockLineEnd(rest, close + 2);
		if (end < 0) return null;
		return { raw: src.slice(0, indent + end), tex, displayMode: true };
	}

	if (hints.hasEnvClose && rest.startsWith('\\begin{')) {
		const env = matchEnvironmentAt(rest, scan);
		if (!env) return null;
		const end = matchBlockLineEnd(rest, env.end);
		if (end < 0) return null;
		return { raw: src.slice(0, indent + end), tex: env.tex, displayMode: true };
	}

	return null;
}

// Find the earliest line-start index after the first newline in `src` (before
// the first blank line) where `matchBlockMath` matches. `marked` calls
// `startBlock` with `e.slice(1)` — so index 0 is mid-line on the current line,
// never a line start — and checks index 0 directly via `tokenizer`. Skipping to
// the first `\n` prevents 1-char prefixes (`\$$x$$`, `x\[a\]`, `a $$x^2$$`)
// from splitting mid-line, and stopping at the first blank line keeps block
// lexing O(paragraph) rather than O(document²).
export function findBlockMathStart(src: string, hints: DocHints = ALL_HINTS): number | undefined {
	if (!hints.anyBlock) return undefined;
	const firstNl = src.indexOf('\n');
	if (firstNl < 0 || isBlankLineBreak(src, firstNl)) return undefined;
	const scan = new SourceScan();
	let lineStart = firstNl + 1;
	while (lineStart < src.length) {
		let j = lineStart;
		while (j < lineStart + 3 && j < src.length && src[j] === ' ') j++;
		const c0 = src[j];
		const c1 = src[j + 1];
		const maybe =
			(hints.hasDoubleDollar && c0 === '$' && c1 === '$') ||
			(c0 === '\\' &&
				((hints.hasBracketClose && c1 === '[') ||
					(hints.hasEnvClose && c1 === 'b' && src.startsWith('\\begin{', j))));
		if (maybe && matchBlockMath(src.slice(lineStart), hints, scan)) return lineStart;
		const nl = src.indexOf('\n', lineStart);
		if (nl < 0 || isBlankLineBreak(src, nl)) break;
		lineStart = nl + 1;
	}
	return undefined;
}

// Match an inline math expression at index 0 of `src`. `prevChar` is the
// character immediately preceding `src[0]` in the enclosing text (if known),
// used to reject single `$` attached to a preceding alphanumeric (`US$5`,
// `foo$bar$`) and regex delimiters (`sed 's/\(foo\)bar/\1/'`, `r"\[(\d+)\]"`).
// Share one `scan` only across calls on suffixes of the same string.
export function matchInlineMath(
	src: string,
	prevChar?: string,
	hints: DocHints = ALL_HINTS,
	scan = new SourceScan(),
): MathMatch | null {
	// 1. Mid-line `$$ ... $$` (display mode inside a paragraph or bubble). Shell
	//    and Make use `$$` too (`echo $$HOME:$$PATH`, `lock.$$`, a PID on each of
	//    two lines), so it must not follow a letter, digit, `_`, `.`, `:` or `/`,
	//    and it closes on its own line, unless it ends that line and the closing
	//    `$$` stands alone on a later one (`The objective is: $$` over a formula).
	//    On one line, words without TeX syntax between two `$$` are prose between
	//    two PIDs (`In bash $$ is the PID; kill $$`).
	if (hints.hasDoubleDollar && src.startsWith('$$')) {
		if (isAsciiAlnum(prevChar) || (prevChar !== undefined && '_.:/'.includes(prevChar))) {
			return null;
		}
		let close = scan.closer(src, 2, '$$', { line: true });
		const sameLine = close >= 0;
		if (!sameLine) {
			if (src.slice(2, scan.lineEnd(src, 2)).trim()) return null;
			close = scan.closer(src, 2, '$$');
			if (close < 0 || !standsAlone(src, close)) return null;
		}
		if (isInlineCloseForbiddenNext(src[close + 2])) return null;
		if (hasUnescapedBacktick(src, 2, close)) return null;
		const tex = src.slice(2, close).trim();
		if (!tex || (sameLine && /\s/.test(tex) && !/[\\^_{}=+]/.test(tex))) return null;
		return { raw: src.slice(0, close + 2), tex, displayMode: true };
	}

	// 2. Inline `\[ ... \]` (display mode).
	if (hints.hasBracketClose && src.startsWith('\\[')) {
		if (isBackslashDelimForbiddenPrev(prevChar)) return null;
		const close = scan.closer(src, 2, '\\]');
		if (close < 0) return null;
		// Escaped Markdown link `\[text\](url)` is not math.
		if (src[close + 2] === '(') return null;
		if (isQuotedRegex(src, close + 2, prevChar)) return null;
		const tex = src.slice(2, close).trim();
		if (!tex || isPlainBracketTag(tex)) return null;
		return { raw: src.slice(0, close + 2), tex, displayMode: true };
	}

	// 3. Inline `\( ... \)` (inline mode).
	if (hints.hasParenClose && src.startsWith('\\(')) {
		if (isBackslashDelimForbiddenPrev(prevChar)) return null;
		const close = scan.closer(src, 2, '\\)');
		if (close < 0) return null;
		if (isQuotedRegex(src, close + 2, prevChar)) return null;
		const tex = src.slice(2, close).trim();
		if (!tex) return null;
		return { raw: src.slice(0, close + 2), tex, displayMode: false };
	}

	// 4. Inline `\begin{ENV} ... \end{ENV}` (display mode so align/equation work).
	if (hints.hasEnvClose && src.startsWith('\\begin{')) {
		const env = matchEnvironmentAt(src, scan);
		if (!env) return null;
		return { raw: env.tex, tex: env.tex, displayMode: true };
	}

	// 5. Inline `$ ... $` with strict anti-false-positive rules for a coding
	//    agent UI (currency `$5-$10`, shell env vars `$HOME/$USER`,
	//    Make/shell `$(a)/$(b)` and `${A}/${B}`, quoted `'^$'` / `"$"`).
	//    Stays single-line so stray `$` on different lines (e.g. prices or
	//    shell snippets) never pair across a line break.
	if (hints.hasSingleDollar && src[0] === '$') {
		if (isAsciiAlnum(prevChar) || prevChar === '\\' || prevChar === '$') return null;
		const first = src[1];
		if (!first || isWhitespace(first) || first === '$' || first === "'" || first === '"') {
			return null;
		}

		// Scan to the VERY FIRST unescaped `$` on the same line. Never skip past
		// an unescaped `$` to match a later one (otherwise "Price is $5 and $x+y$"
		// would capture "5 and $x+y" as one broken formula).
		for (let i = 1; i < src.length; i++) {
			const ch = src[i];
			if (ch === '\\') {
				const next = src[i + 1];
				if (next !== undefined && next !== '\n' && next !== '\r') i++;
				continue;
			}
			if (ch === '`' || ch === '\n' || ch === '\r') {
				// Unescaped backtick belongs to a code span; single `$...$` never crosses lines.
				return null;
			}
			if (ch === '$') {
				if (i === 1) return null;
				if (isWhitespace(src[i - 1])) return null;
				if (isInlineCloseForbiddenNext(src[i + 1])) return null;
				const tex = src.slice(1, i);
				return { raw: src.slice(0, i + 1), tex, displayMode: false };
			}
		}
	}

	return null;
}

// Find the earliest candidate inline math opener in `src`. One regex finds
// whichever of `$` and `\` comes first, so neither a large non-math paragraph
// nor a single distant `$` or `\` is rescanned on each of `marked`'s calls.
export function findInlineMathStart(src: string, hints: DocHints = ALL_HINTS): number | undefined {
	if (!hints.anyInline) return undefined;
	const wantDollar = hints.hasSingleDollar || hints.hasDoubleDollar;
	const wantSlash = hints.hasParenClose || hints.hasBracketClose || hints.hasEnvClose;
	const re = wantDollar && wantSlash ? /[$\\]/g : wantDollar ? /\$/g : /\\/g;
	for (let m = re.exec(src); m; m = re.exec(src)) {
		const i = m.index;
		if (src[i] === '\\') {
			const next = src[i + 1];
			if (next === '(' && hints.hasParenClose) {
				if (i === 0 || !isBackslashDelimForbiddenPrev(src[i - 1])) return i;
			} else if (next === '[' && hints.hasBracketClose) {
				if (i === 0 || !isBackslashDelimForbiddenPrev(src[i - 1])) return i;
			} else if (next === 'b' && hints.hasEnvClose && src.startsWith('\\begin{', i)) {
				return i;
			}
			// Skip escaped char pair (`\\`, `\$`, etc.) so `\\(` and `\$` are ignored.
			re.lastIndex = i + 2;
		} else if (src[i + 1] === '$') {
			if (hints.hasDoubleDollar) return i;
			re.lastIndex = i + 2;
		} else if (hints.hasSingleDollar && (i === 0 || !isAsciiAlnum(src[i - 1]))) {
			return i;
		}
	}
	return undefined;
}

// The character just before `src` when the preceding inline token is plain
// text, so `matchInlineMath` can enforce its preceding-character rules at token
// boundaries (formatted tokens like `**bold**` end in `*`, which no rule
// rejects). It is read from `source`, the string `src` is a suffix of, not from
// the token's `raw`: marked grows a text run's `raw` by concatenation, and
// indexing it would flatten the whole run on every call.
function prevTokenChar(tokens: Token[], source: string, src: string): string | undefined {
	return tokens.at(-1)?.type === 'text' ? source[source.length - src.length - 1] : undefined;
}

interface MathToken {
	type: 'mathBlock' | 'mathInline';
	raw: string;
	tex: string;
	displayMode: boolean;
}

// Build the `marked` math extension (block + inline tokenizers plus an `image`
// renderer wrapper). `marked`'s `Renderer.image` computes alt text via
// `parseInline(tokens, textRenderer)`, which still invokes custom extension
// renderers; guarding `image` with `plainTextDepth` makes math inside image
// alt text (e.g. `![plot of $D_{KL}$](plot.png)`) emit raw source text instead
// of HTML or placeholder markup.
export function createMathExtension(
	emit: (tex: string, displayMode: boolean, block: boolean) => string,
): MarkedExtension {
	let plainTextDepth = 0;
	let hints: DocHints = ALL_HINTS;
	// marked hands every inline tokenizer call over one source the same tokens
	// array, and tries the tokenizer at each position before lexing text there,
	// so the first call's `src` holds every text token a later call looks back on.
	const inlineSources = new WeakMap<Token[], { text: string; scan: SourceScan }>();
	return {
		hooks: {
			preprocess(markdown: string) {
				hints = scanDocHints(markdown);
				return markdown;
			},
			postprocess(html: string) {
				hints = ALL_HINTS;
				return html;
			},
		},
		renderer: {
			image(this: Renderer, token: Tokens.Image) {
				if (!token.tokens) return false;
				let alt: string;
				plainTextDepth++;
				try {
					alt = this.parser.parseInline(token.tokens, this.parser.textRenderer);
				} finally {
					plainTextDepth--;
				}
				return Renderer.prototype.image.call(this, {
					...token,
					text: alt,
					// Marked's Renderer.image re-runs parseInline(tokens, textRenderer)
					// whenever `tokens` is truthy; omit it so our plain-text `alt` stands.
					tokens: undefined as unknown as Token[],
				});
			},
		},
		extensions: [
			{
				name: 'mathBlock',
				level: 'block',
				start(src: string) {
					return findBlockMathStart(src, hints);
				},
				tokenizer(src: string) {
					if (!hints.anyBlock) return undefined;
					const hit = matchBlockMath(src, hints);
					if (!hit) return undefined;
					return {
						type: 'mathBlock',
						raw: hit.raw,
						tex: hit.tex,
						displayMode: hit.displayMode,
					};
				},
				renderer(token) {
					const t = token as unknown as MathToken;
					if (plainTextDepth > 0) return t.raw;
					return emit(t.tex, t.displayMode, true) + '\n';
				},
			},
			{
				name: 'mathInline',
				level: 'inline',
				start(src: string) {
					return findInlineMathStart(src, hints);
				},
				tokenizer(src: string, tokens: Token[]) {
					if (!hints.anyInline) return undefined;
					let source = inlineSources.get(tokens);
					if (!source) inlineSources.set(tokens, (source = { text: src, scan: new SourceScan() }));
					const prev = prevTokenChar(tokens, source.text, src);
					const hit = matchInlineMath(src, prev, hints, source.scan);
					if (!hit) return undefined;
					return {
						type: 'mathInline',
						raw: hit.raw,
						tex: hit.tex,
						displayMode: hit.displayMode,
					};
				},
				renderer(token) {
					const t = token as unknown as MathToken;
					if (plainTextDepth > 0) return t.raw;
					return emit(t.tex, t.displayMode, false);
				},
			},
		],
	};
}

// Match a fenced code block (``` or ~~~) at the start of a line in plain text
// so pasted code blocks inside operator bubbles never have math rendered.
function matchPlainCodeFence(src: string, at: number): number {
	let i = at;
	while (i < at + 3 && i < src.length && src[i] === ' ') i++;
	const ch = src[i];
	if (ch !== '`' && ch !== '~') return -1;
	let len = 0;
	while (i + len < src.length && src[i + len] === ch) len++;
	if (len < 3) return -1;
	// Advance past info string to next line. Per CommonMark, a backtick fence's
	// info string cannot contain backticks (otherwise ```foo``` is an inline code
	// span, not an unclosed fence).
	const firstNl = src.indexOf('\n', i + len);
	const infoEnd = firstNl < 0 ? src.length : firstNl;
	if (ch === '`' && src.slice(i + len, infoEnd).includes('`')) return -1;
	if (firstNl < 0) return src.length;
	let pos = firstNl + 1;
	while (pos < src.length) {
		let j = pos;
		while (j < pos + 3 && j < src.length && src[j] === ' ') j++;
		let closeLen = 0;
		while (j + closeLen < src.length && src[j + closeLen] === ch) closeLen++;
		if (closeLen >= len) {
			let k = j + closeLen;
			while (k < src.length && (src[k] === ' ' || src[k] === '\t' || src[k] === '\r')) k++;
			if (k === src.length || src[k] === '\n') {
				return k === src.length ? k : k + 1;
			}
		}
		const nl = src.indexOf('\n', pos);
		if (nl < 0) return src.length;
		pos = nl + 1;
	}
	return src.length;
}

// Match an inline backtick code span at `at` (CommonMark matching-length rule).
function matchPlainCodeSpan(src: string, at: number): number {
	if (src[at] !== '`') return -1;
	let ticks = 0;
	while (at + ticks < src.length && src[at + ticks] === '`') ticks++;
	let i = at + ticks;
	while (i < src.length) {
		if (src[i] === '`') {
			let close = 0;
			while (i + close < src.length && src[i + close] === '`') close++;
			if (close === ticks) return i + close;
			i += close;
		} else {
			i++;
		}
	}
	return -1;
}

// renderPlainWithMath renders plain text (preserving whitespace/newlines via
// `white-space: pre-wrap` and escaping all HTML) while typesetting LaTeX math
// delimiters (`$$...$$`, `$...$`, `\[...\]`, `\(...\)`, `\begin{...}`). Used
// for operator chat bubbles so pasted code/paths/#comments stay verbatim while
// pasted or typed equations render cleanly.
export function renderPlainWithMath(text: string | undefined | null): string {
	if (!text) return '';
	const docHints = scanDocHints(text);
	if (!docHints.anyInline) return escapeHtml(text);
	const scan = new SourceScan();

	// Track last closer offset per delimiter so unclosed delimiters past the last
	// closer skip in O(1) without slicing or rescanning to EOF.
	const lastDD = docHints.hasDoubleDollar ? text.lastIndexOf('$$') : -1;
	const lastBracket = docHints.hasBracketClose ? text.lastIndexOf('\\]') : -1;
	const lastParen = docHints.hasParenClose ? text.lastIndexOf('\\)') : -1;
	const lastEnv = docHints.hasEnvClose ? text.lastIndexOf('\\end{') : -1;
	const lastDollar = docHints.hasSingleDollar ? text.lastIndexOf('$') : -1;
	const hintsAt = (pos: number): DocHints => {
		const hasDoubleDollar = pos + 2 <= lastDD;
		const hasSingleDollar = pos + 1 <= lastDollar;
		const hasBracketClose = pos + 2 <= lastBracket;
		const hasParenClose = pos + 2 <= lastParen;
		const hasEnvClose = pos + 7 <= lastEnv;
		return {
			hasDoubleDollar,
			hasSingleDollar,
			hasBracketClose,
			hasParenClose,
			hasEnvClose,
			anyBlock: hasDoubleDollar || hasBracketClose || hasEnvClose,
			anyInline:
				hasDoubleDollar || hasSingleDollar || hasBracketClose || hasParenClose || hasEnvClose,
		};
	};

	let out = '';
	let plainStart = 0;
	const flushPlain = (end: number) => {
		if (end > plainStart) out += escapeHtml(text.slice(plainStart, end));
	};

	let i = 0;
	let afterEscapedBoundary = false;
	while (i < text.length) {
		const atLineStart = i === 0 || text[i - 1] === '\n';

		// Skip fenced code blocks verbatim.
		if (atLineStart) {
			const fenceEnd = matchPlainCodeFence(text, i);
			if (fenceEnd > i) {
				i = fenceEnd;
				afterEscapedBoundary = false;
				continue;
			}
		}

		const ch = text[i];

		// Skip inline code spans verbatim.
		if (ch === '`') {
			const spanEnd = matchPlainCodeSpan(text, i);
			if (spanEnd > i) {
				i = spanEnd;
				afterEscapedBoundary = false;
				continue;
			}
			i++;
			afterEscapedBoundary = false;
			continue;
		}

		// Skip escaped pairs `\\` and `\$` so `\\(` and `\$5` stay literal, while
		// still letting a real opener immediately after (`\\$x$` or `\$$x$`) match.
		if (ch === '\\') {
			const next = text[i + 1];
			if (next === '\\' || next === '$') {
				i += 2;
				afterEscapedBoundary = true;
				continue;
			}
		}

		// Standalone display block on its own line: consume at most one adjacent
		// newline before/after so `white-space: pre-wrap` doesn't render extra
		// blank lines above and below the block-level `.katex-display`.
		if (atLineStart && (ch === '$' || ch === '\\' || ch === ' ')) {
			const posHints = hintsAt(i);
			const blk = posHints.anyBlock ? matchBlockMath(text.slice(i), posHints, scan) : null;
			if (blk) {
				// Trim a single newline immediately before this standalone block (if
				// there was preceding text on an earlier line) so pre-wrap doesn't add
				// an extra blank row before the display box.
				let flushEnd = i;
				if (flushEnd > plainStart && text[flushEnd - 1] === '\n') {
					flushEnd--;
					if (flushEnd > plainStart && text[flushEnd - 1] === '\r') flushEnd--;
				}
				flushPlain(flushEnd);
				out += renderMathToHtml(blk.tex, true);
				i += blk.raw.length; // blk.raw already consumed its trailing \n
				plainStart = i;
				afterEscapedBoundary = false;
				continue;
			}
		}

		// Inline math (including mid-line `$$...$$`, `\[...\]`, `\(...\)`, `$...$`).
		if (ch === '$' || ch === '\\') {
			const posHints = hintsAt(i);
			const prev = afterEscapedBoundary ? undefined : i > 0 ? text[i - 1] : undefined;
			const hit = posHints.anyInline
				? matchInlineMath(text.slice(i), prev, posHints, scan)
				: null;
			if (hit) {
				flushPlain(i);
				out += renderMathToHtml(hit.tex, hit.displayMode);
				i += hit.raw.length;
				plainStart = i;
				afterEscapedBoundary = false;
				continue;
			}
		}

		i++;
		afterEscapedBoundary = false;
	}

	flushPlain(text.length);
	return out;
}
