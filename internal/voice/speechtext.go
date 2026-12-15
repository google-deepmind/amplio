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
	"path"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// DefaultSpeechChunkRunes keeps each TTS request short enough for fast
	// first-byte streaming and consistent long-form prosody.
	DefaultSpeechChunkRunes = 420
	maxSpeechChunkRunes     = 600
)

var (
	reMDImage       = regexp.MustCompile(`!\[([^\]]*)\]\([^)]+\)`)
	reMDLink        = regexp.MustCompile(`\[([^\]]+)\]\([^)]+\)`)
	reHTMLTag       = regexp.MustCompile(`</?[a-zA-Z][^>]*>`)
	reHeadingPrefix = regexp.MustCompile(`^\s{0,3}#{1,6}\s+`)
	reQuotePrefix   = regexp.MustCompile(`^\s*>\s?`)
	reHRule         = regexp.MustCompile(`^\s*([-*_]\s*){3,}$`)
	reBulletPrefix  = regexp.MustCompile(`^\s*[-*+]\s+`)
	reOrderedPrefix = regexp.MustCompile(`^\s*\d+[.)]\s+`)
	reTableSep      = regexp.MustCompile(`^\s*\|?(\s*:?-+:?\s*\|)+\s*:?-+:?\s*\|?\s*$`)
	reBareURL       = regexp.MustCompile(`https?://[^\s)\]>]+`)
	reLongPath      = regexp.MustCompile(`(^|[^A-Za-z0-9._~+/-])([A-Za-z0-9._~+-]*(?:/[A-Za-z0-9._~+-]+){3,}(?::\d+(?:-\d+|:\d+)?)?)`)
	reMultiSpace    = regexp.MustCompile(`[ \t]{2,}`)
	// Match tech identifiers with hyphens/underscores (e.g. "my-cli",
	// "gemini-3.8-flash-tts", "brief_model") while leaving standalone "-5" alone.
	reTechToken = regexp.MustCompile(`\b[A-Za-z][A-Za-z0-9.]*(?:[-_][A-Za-z0-9.]+)+\b`)
)

// CleanMarkdownForSpeech converts Markdown assistant replies into natural
// spoken paragraphs suitable for neural TTS: strips markup, folds fenced code
// blocks and large tables into brief spoken callouts, shortens long file paths,
// and spaces hyphenated technical identifiers so numbers aren't misread.
func CleanMarkdownForSpeech(md string) string {
	md = strings.ReplaceAll(md, "\r\n", "\n")
	md = strings.ReplaceAll(md, "\r", "\n")
	zh := isChineseDominant(md)

	lines := strings.Split(md, "\n")
	var paras []string
	var cur []string

	flush := func() {
		if len(cur) == 0 {
			return
		}
		joined := strings.TrimSpace(strings.Join(cur, " "))
		if joined != "" {
			paras = append(paras, joined)
		}
		cur = cur[:0]
	}

	i := 0
	for i < len(lines) {
		line := lines[i]
		trimmed := strings.TrimSpace(line)

		// Fenced code block (``` or ~~~).
		if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			flush()
			fence := trimmed[:3]
			lang := strings.TrimSpace(strings.TrimPrefix(trimmed, fence))
			if sp := strings.IndexAny(lang, " \t"); sp >= 0 {
				lang = lang[:sp]
			}
			i++
			for i < len(lines) && !strings.HasPrefix(strings.TrimSpace(lines[i]), fence) {
				i++
			}
			if i < len(lines) {
				i++ // skip closing fence
			}
			paras = append(paras, codeBlockNotice(lang, zh))
			continue
		}

		// Markdown pipe table: header row + separator row + body rows.
		if strings.Contains(trimmed, "|") && i+1 < len(lines) && reTableSep.MatchString(lines[i+1]) {
			flush()
			header := splitTableRow(trimmed)
			i += 2
			var rows [][]string
			for i < len(lines) {
				rt := strings.TrimSpace(lines[i])
				if rt == "" || !strings.Contains(rt, "|") {
					break
				}
				rows = append(rows, splitTableRow(rt))
				i++
			}
			if spoken := formatTableForSpeech(header, rows, zh); spoken != "" {
				paras = append(paras, spoken)
			}
			continue
		}

		// Blank line or horizontal rule separates paragraphs.
		if trimmed == "" || reHRule.MatchString(trimmed) {
			flush()
			i++
			continue
		}

		// Heading gets its own spoken sentence with terminal punctuation.
		if reHeadingPrefix.MatchString(line) {
			flush()
			h := reHeadingPrefix.ReplaceAllString(line, "")
			h = cleanInlineMarkdown(h, zh)
			if h != "" {
				paras = append(paras, ensureSentenceEnd(h, zh))
			}
			i++
			continue
		}

		// Strip blockquote / list markers cleanly; each list item is its own
		// short sentence so TTS pauses naturally between bullets.
		isList := false
		work := reQuotePrefix.ReplaceAllString(line, "")
		if reBulletPrefix.MatchString(work) {
			isList = true
			work = reBulletPrefix.ReplaceAllString(work, "")
		} else if reOrderedPrefix.MatchString(work) {
			isList = true
			work = reOrderedPrefix.ReplaceAllString(work, "")
		}

		cleaned := cleanInlineMarkdown(work, zh)
		if cleaned == "" {
			i++
			continue
		}
		if isList {
			flush()
			paras = append(paras, ensureSentenceEnd(cleaned, zh))
		} else {
			cur = append(cur, cleaned)
		}
		i++
	}
	flush()

	return strings.TrimSpace(strings.Join(paras, "\n\n"))
}

// ChunkSpeechText splits cleaned spoken text into natural chunks of roughly
// maxRunes (defaulting to DefaultSpeechChunkRunes) without breaking sentences
// or UTF-8 runes when avoidable.
func ChunkSpeechText(text string, maxRunes int) []string {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	if maxRunes <= 0 {
		maxRunes = DefaultSpeechChunkRunes
	}
	if maxRunes > maxSpeechChunkRunes {
		maxRunes = maxSpeechChunkRunes
	}

	rawParas := strings.Split(text, "\n\n")
	var chunks []string
	var buf strings.Builder
	bufRunes := 0

	flushBuf := func() {
		if s := strings.TrimSpace(buf.String()); s != "" {
			chunks = append(chunks, s)
		}
		buf.Reset()
		bufRunes = 0
	}

	for _, p := range rawParas {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		pLen := utf8.RuneCountInString(p)
		if pLen <= maxRunes {
			if bufRunes > 0 && bufRunes+2+pLen > maxRunes {
				flushBuf()
			}
			if bufRunes > 0 {
				buf.WriteString("\n\n")
				bufRunes += 2
			}
			buf.WriteString(p)
			bufRunes += pLen
			continue
		}

		// Oversized paragraph: flush accumulator, then split by sentence/clause.
		flushBuf()
		for _, piece := range splitLongParagraph(p, maxRunes) {
			if piece != "" {
				chunks = append(chunks, piece)
			}
		}
	}
	flushBuf()
	return chunks
}

func splitLongParagraph(p string, maxRunes int) []string {
	runes := []rune(p)
	var out []string
	for len(runes) > maxRunes {
		cut := findBestSplit(runes[:maxRunes+1])
		piece := strings.TrimSpace(string(runes[:cut]))
		if piece != "" {
			out = append(out, piece)
		}
		runes = []rune(strings.TrimSpace(string(runes[cut:])))
	}
	if s := strings.TrimSpace(string(runes)); s != "" {
		out = append(out, s)
	}
	return out
}

// findBestSplit prefers a sentence terminator in the back half of window, then
// a clause boundary, then whitespace, falling back to a clean rune boundary.
func findBestSplit(window []rune) int {
	n := len(window) - 1
	floor := n / 2
	// 1. Sentence boundaries.
	for i := n; i >= floor; i-- {
		r := window[i]
		if r == '。' || r == '！' || r == '？' || r == '\n' {
			return i + 1
		}
		if (r == '.' || r == '!' || r == '?') && (i == n || unicode.IsSpace(window[i+1])) {
			return i + 1
		}
	}
	// 2. Clause boundaries.
	for i := n; i >= floor; i-- {
		r := window[i]
		if r == '；' || r == '，' || r == '、' || r == ';' || r == ',' {
			return i + 1
		}
	}
	// 3. Whitespace boundary.
	for i := n; i >= floor; i-- {
		if unicode.IsSpace(window[i]) {
			return i + 1
		}
	}
	return n
}

func isChineseDominant(s string) bool {
	var han, letters int
	for _, r := range s {
		if unicode.Is(unicode.Han, r) {
			han++
			letters++
		} else if unicode.IsLetter(r) {
			letters++
		}
	}
	if letters == 0 {
		return false
	}
	return han*100 >= letters*12
}

func codeBlockNotice(lang string, zh bool) string {
	lang = strings.TrimSpace(lang)
	if zh {
		if lang != "" && len(lang) <= 16 {
			return "这里有一段 " + normalizeTechTokens(lang) + " 代码，略过朗读。"
		}
		return "这里有一段代码，略过朗读。"
	}
	if lang != "" && len(lang) <= 16 {
		return "There is a " + normalizeTechTokens(lang) + " code block here, omitted from playback."
	}
	return "Code block omitted from playback."
}

func splitTableRow(line string) []string {
	line = strings.TrimSpace(line)
	line = strings.TrimPrefix(line, "|")
	line = strings.TrimSuffix(line, "|")
	parts := strings.Split(line, "|")
	out := make([]string, len(parts))
	for i, p := range parts {
		out[i] = strings.TrimSpace(p)
	}
	return out
}

func formatTableForSpeech(header []string, rows [][]string, zh bool) string {
	if len(rows) == 0 {
		return ""
	}
	if len(header) > 3 || len(rows) > 3 {
		if zh {
			return "这里有一个对比表格，具体数值可以看屏幕。"
		}
		return "There is a comparison table here; see the screen for details."
	}
	var parts []string
	for _, row := range rows {
		var cells []string
		for c := 0; c < len(row) && c < len(header); c++ {
			val := cleanInlineMarkdown(row[c], zh)
			if val == "" || val == "—" || val == "-" {
				continue
			}
			col := cleanInlineMarkdown(header[c], zh)
			if c == 0 || col == "" {
				cells = append(cells, val)
			} else if zh {
				cells = append(cells, col+"为"+val)
			} else {
				cells = append(cells, col+": "+val)
			}
		}
		if len(cells) > 0 {
			sep := ", "
			if zh {
				sep = "，"
			}
			parts = append(parts, ensureSentenceEnd(strings.Join(cells, sep), zh))
		}
	}
	return strings.Join(parts, " ")
}

func cleanInlineMarkdown(s string, zh bool) string {
	// Images & links: keep human-readable label.
	s = reMDImage.ReplaceAllString(s, "$1")
	s = reMDLink.ReplaceAllString(s, "$1")

	// Replace HTML <br> with a locale-appropriate pause, strip remaining tags.
	brPause := ", "
	if zh {
		brPause = "，"
	}
	s = strings.ReplaceAll(s, "<br>", brPause)
	s = strings.ReplaceAll(s, "<br/>", brPause)
	s = strings.ReplaceAll(s, "<br />", brPause)
	s = reHTMLTag.ReplaceAllString(s, " ")

	// Strip backticks before path/URL shortening so `path/to/file` simplifies cleanly.
	s = strings.ReplaceAll(s, "`", "")

	// Shorten bare URLs to domain or brief spoken word.
	s = reBareURL.ReplaceAllStringFunc(s, func(u string) string {
		trimmed := strings.TrimPrefix(strings.TrimPrefix(u, "https://"), "http://")
		host, _, _ := strings.Cut(trimmed, "/")
		if host != "" && len(host) <= 32 {
			return host
		}
		if zh {
			return "链接"
		}
		return "link"
	})

	// Shorten long absolute or relative file paths to their basename (drop line suffixes).
	s = shortenLongPaths(s)

	// Remove emphasis & strikethrough delimiters.
	s = strings.ReplaceAll(s, "***", "")
	s = strings.ReplaceAll(s, "**", "")
	s = strings.ReplaceAll(s, "__", "")
	s = strings.ReplaceAll(s, "~~", "")
	// Strip standalone emphasis asterisks around words while keeping math like "2 * 3".
	s = stripEmphasisAsterisks(s)

	// Remove decorative symbol/emoji prefixes that read awkwardly aloud.
	s = stripDecorativeSymbols(s)

	// Normalize hyphenated/underscored tech identifiers so TTS pronounces
	// versions cleanly (e.g. "gemini-3.8-flash-tts" -> "gemini 3.8 flash tts").
	s = normalizeTechTokens(s)

	s = reMultiSpace.ReplaceAllString(s, " ")
	s = CollapseCJKSpaces(strings.TrimSpace(s))
	return strings.TrimSpace(s)
}

func shortenLongPaths(s string) string {
	idxs := reLongPath.FindAllStringSubmatchIndex(s, -1)
	if len(idxs) == 0 {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	last := 0
	for _, m := range idxs {
		b.WriteString(s[last:m[0]])
		prefix := s[m[2]:m[3]]
		p := s[m[4]:m[5]]
		noLine := p
		if slash := strings.LastIndex(p, "/"); slash >= 0 {
			if rel := strings.IndexByte(p[slash+1:], ':'); rel >= 0 {
				noLine = p[:slash+1+rel]
			}
		}
		dir, base := path.Split(noLine)
		b.WriteString(prefix)
		// Only a named file under named directories is a path; number runs such
		// as dates or ratios (2026/12/15/notes, 1/2/3/4) are read as written.
		if hasLetter(dir) && hasLetter(base) {
			b.WriteString(base)
		} else {
			b.WriteString(p)
		}
		last = m[1]
	}
	b.WriteString(s[last:])
	return b.String()
}

func hasLetter(s string) bool { return strings.ContainsFunc(s, unicode.IsLetter) }

func normalizeTechTokens(s string) string {
	return reTechToken.ReplaceAllStringFunc(s, func(tok string) string {
		r := strings.ReplaceAll(tok, "-", " ")
		r = strings.ReplaceAll(r, "_", " ")
		return r
	})
}

func stripEmphasisAsterisks(s string) string {
	if !strings.ContainsRune(s, '*') {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	runes := []rune(s)
	for i, r := range runes {
		if r == '*' {
			prevSpace := i == 0 || unicode.IsSpace(runes[i-1])
			nextSpace := i == len(runes)-1 || unicode.IsSpace(runes[i+1])
			if !prevSpace || !nextSpace {
				continue
			}
		}
		b.WriteRune(r)
	}
	return b.String()
}

func stripDecorativeSymbols(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		// Drop variation selectors and pictographic/dingbat emoji (✅, ❌, 🔊, 🎁, etc.).
		if r == 0xFE0F || r == 0xFE0E ||
			(r >= 0x2600 && r <= 0x27BF) ||
			(r >= 0x1F300 && r <= 0x1FAFF) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func ensureSentenceEnd(s string, zh bool) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	last, _ := utf8.DecodeLastRuneInString(s)
	switch last {
	case '。', '！', '？', '：', '.', '!', '?', ':':
		return s
	}
	if zh {
		return s + "。"
	}
	return s + "."
}
