// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package voice

import (
	"strings"
	"unicode"
)

// isSpacelessCJK reports whether r belongs to a CJK script or fullwidth
// punctuation range that does not use inter-word ASCII spaces (Han, Hiragana,
// Katakana, Bopomofo, CJK punctuation, and fullwidth punctuation excluding
// fullwidth ASCII letters and digits).
func isSpacelessCJK(r rune) bool {
	if unicode.Is(unicode.Han, r) ||
		unicode.Is(unicode.Hiragana, r) ||
		unicode.Is(unicode.Katakana, r) ||
		unicode.Is(unicode.Bopomofo, r) {
		return true
	}
	if r >= 0x3001 && r <= 0x303F {
		return true
	}
	if r >= 0xFF61 && r <= 0xFF9F {
		return true
	}
	if r >= 0xFF01 && r <= 0xFF60 {
		// Exclude fullwidth digits (FF10-FF19) and Latin letters (FF21-FF3A, FF41-FF5A).
		if (r >= 0xFF10 && r <= 0xFF19) || (r >= 0xFF21 && r <= 0xFF3A) || (r >= 0xFF41 && r <= 0xFF5A) {
			return false
		}
		return true
	}
	return false
}

// isCJKClosingPunct reports whether r is a CJK / fullwidth punctuation mark
// that attaches tightly to the preceding token even when that token is Latin
// (e.g. "git diff ，" → "git diff，", "test 。" → "test。").
func isCJKClosingPunct(r rune) bool {
	switch r {
	case '、', '。', '》', '」', '』', '】', '〕', '〗', '〙', '〛',
		'，', '．', '；', '：', '？', '！', '）', '］', '｝':
		return true
	default:
		return false
	}
}

// isCJKOpeningPunct reports whether r is a CJK / fullwidth opening bracket
// that attaches tightly to the following token even when that token is Latin
// (e.g. "（ git ）" → "（git）").
func isCJKOpeningPunct(r rune) bool {
	switch r {
	case '《', '「', '『', '【', '〔', '〖', '〘', '〚', '（', '［', '｛':
		return true
	default:
		return false
	}
}

// CollapseCJKSpaces removes stray ASCII spaces between adjacent spaceless CJK
// runes (and tight CJK punctuation) while preserving spaces on CJK↔Latin word
// transitions (e.g. "请 帮我 检查 这个 git diff ， 跑一遍 test 。" →
// "请帮我检查这个 git diff，跑一遍 test。").
func CollapseCJKSpaces(s string) string {
	if !strings.ContainsRune(s, ' ') {
		return s
	}
	runes := []rune(s)
	out := make([]rune, 0, len(runes))
	for i := 0; i < len(runes); i++ {
		if runes[i] != ' ' {
			out = append(out, runes[i])
			continue
		}
		// Find the end of this run of ASCII spaces.
		j := i
		for j < len(runes) && runes[j] == ' ' {
			j++
		}
		if len(out) > 0 && j < len(runes) {
			prev, next := out[len(out)-1], runes[j]
			if (isSpacelessCJK(prev) && isSpacelessCJK(next)) ||
				isCJKClosingPunct(next) ||
				isCJKClosingPunct(prev) ||
				isCJKOpeningPunct(prev) {
				i = j - 1
				continue
			}
		}
		out = append(out, runes[i:j]...)
		i = j - 1
	}
	return string(out)
}

// isVocabEcho reports whether an interim transcript is a pure comma-separated
// echo of quoted customVocabulary entries (a known Pass-1 silence artifact on
// live ASR models, e.g. "'timeout', 'git diff', 'Amplio'").
func isVocabEcho(text string, vocab []string) bool {
	if len(vocab) < 2 || !strings.Contains(text, "'") || !strings.Contains(text, ",") {
		return false
	}
	set := make(map[string]struct{}, len(vocab))
	for _, v := range vocab {
		set[strings.ToLower(strings.TrimSpace(v))] = struct{}{}
	}
	parts := strings.Split(text, ",")
	if len(parts) < 2 {
		return false
	}
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if len(p) < 2 || p[0] != '\'' || p[len(p)-1] != '\'' {
			return false
		}
		term := strings.ToLower(strings.TrimSpace(p[1 : len(p)-1]))
		if _, ok := set[term]; !ok {
			return false
		}
	}
	return true
}
