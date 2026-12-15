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

// Pure helpers for voice dictation: transcript formatting, and when Escape
// cancels a recording.

const CJK_CLOSING_PUNCT = new Set([
  "、",
  "。",
  "》",
  "」",
  "』",
  "】",
  "〕",
  "〗",
  "〙",
  "〛",
  "，",
  "．",
  "；",
  "：",
  "？",
  "！",
  "）",
  "］",
  "｝",
]);

const CJK_OPENING_PUNCT = new Set([
  "《",
  "「",
  "『",
  "【",
  "〔",
  "〖",
  "〘",
  "〚",
  "（",
  "［",
  "｛",
]);

const ASCII_CLOSING_PUNCT = new Set([",", ".", ";", ":", "?", "!", ")", "]", "}"]);
const ASCII_OPENING_PUNCT = new Set(["(", "[", "{", "/", "`", '"', "'"]);

/** Reports whether ch is a CJK rune that does not use inter-word ASCII spaces. */
export function isSpacelessCJK(ch: string): boolean {
  if (!ch) return false;
  const cp = ch.codePointAt(0)!;
  if (
    (cp >= 0x4e00 && cp <= 0x9fff) || // CJK Unified Ideographs
    (cp >= 0x3400 && cp <= 0x4dbf) || // CJK Extension A
    (cp >= 0x3040 && cp <= 0x30ff) || // Hiragana + Katakana
    (cp >= 0x3100 && cp <= 0x312f) || // Bopomofo
    (cp >= 0x3001 && cp <= 0x303f) || // CJK Symbols and Punctuation
    (cp >= 0xff61 && cp <= 0xff9f) || // Halfwidth Katakana
    (cp >= 0x20000 && cp <= 0x2a6df) // CJK Extension B
  ) {
    return true;
  }
  if (cp >= 0xff01 && cp <= 0xff60) {
    // Exclude fullwidth ASCII digits and Latin letters.
    if (
      (cp >= 0xff10 && cp <= 0xff19) ||
      (cp >= 0xff21 && cp <= 0xff3a) ||
      (cp >= 0xff41 && cp <= 0xff5a)
    ) {
      return false;
    }
    return true;
  }
  return false;
}

/**
 * Collapses stray ASCII spaces between adjacent spaceless CJK characters and
 * tight CJK punctuation while keeping spaces on CJK↔Latin word boundaries.
 */
export function collapseCJKSpaces(s: string): string {
  if (!s.includes(" ")) return s;
  const chars = Array.from(s);
  const out: string[] = [];
  for (let i = 0; i < chars.length; i++) {
    if (chars[i] !== " ") {
      out.push(chars[i]);
      continue;
    }
    let j = i;
    while (j < chars.length && chars[j] === " ") j++;
    if (out.length > 0 && j < chars.length) {
      const prev = out[out.length - 1];
      const next = chars[j];
      if (
        (isSpacelessCJK(prev) && isSpacelessCJK(next)) ||
        CJK_CLOSING_PUNCT.has(next) ||
        CJK_CLOSING_PUNCT.has(prev) ||
        CJK_OPENING_PUNCT.has(prev)
      ) {
        i = j - 1;
        continue;
      }
    }
    for (let k = i; k < j; k++) out.push(" ");
    i = j - 1;
  }
  return out.join("");
}

/** Normalizes spacing on an ASR transcript fragment. */
export function sanitizeTranscript(raw: string): string {
  return collapseCJKSpaces(raw).trim();
}

function lastChar(s: string): string {
  const arr = Array.from(s);
  return arr.length ? arr[arr.length - 1] : "";
}

function firstChar(s: string): string {
  const arr = Array.from(s);
  return arr.length ? arr[0] : "";
}

/**
 * Returns the separator (" " or "") to insert between `before` and `next` so
 * Chinese-Chinese joins without a space while Chinese↔English and English↔English
 * keep a clean space.
 */
export function transcriptSeparator(before: string, next: string): string {
  if (!before || !next) return "";
  const prev = lastChar(before);
  const head = firstChar(next);
  if (/\s/.test(prev) || /\s/.test(head)) return "";
  if (CJK_OPENING_PUNCT.has(prev) || ASCII_OPENING_PUNCT.has(prev)) return "";
  if (CJK_CLOSING_PUNCT.has(head) || ASCII_CLOSING_PUNCT.has(head)) return "";
  if (isSpacelessCJK(prev) && isSpacelessCJK(head)) return "";
  return " ";
}

/**
 * Inserts a dictated transcript into `draft` at [selStart, selEnd] with
 * CJK-aware leading and trailing spacing, returning the updated text and caret.
 */
export function insertTranscript(
  draft: string,
  selStart: number,
  selEnd: number,
  rawTranscript: string,
): { text: string; caret: number } {
  const chunk = sanitizeTranscript(rawTranscript);
  const start = Math.max(0, Math.min(selStart, draft.length));
  const end = Math.max(start, Math.min(selEnd, draft.length));
  if (!chunk) return { text: draft, caret: end };

  const before = draft.slice(0, start);
  const after = draft.slice(end);
  const lead = transcriptSeparator(before, chunk);
  const trail = transcriptSeparator(chunk, after);
  const inserted = lead + chunk;
  return {
    text: before + inserted + trail + after,
    caret: before.length + inserted.length,
  };
}

/**
 * Reports whether an Escape keydown should cancel the recording in `composer`
 * (the form around the mic). It doesn't while an IME composes, once another
 * handler claimed the key, or while a modal dialog or one of the composer's
 * pickers or option forms is open: a picker only claims Escape while it holds
 * the focus, and Safari and macOS Firefox don't focus a clicked button.
 */
export function escapeCancelsRecording(
  e: Pick<KeyboardEvent, "key" | "isComposing" | "defaultPrevented">,
  doc: Pick<ParentNode, "querySelector">,
  composer: Pick<ParentNode, "querySelector"> | null | undefined,
): boolean {
  if (e.key !== "Escape" || e.isComposing || e.defaultPrevented) return false;
  if (doc.querySelector("dialog[open]")) return false;
  return !composer?.querySelector('[aria-expanded="true"]');
}
