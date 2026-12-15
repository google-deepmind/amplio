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
	"testing"
	"unicode/utf8"
)

func TestCleanMarkdownForSpeech(t *testing.T) {
	t.Parallel()

	md := `### 1. 实测结论

**完全可以**，推荐用 ` + "`gemini-3.8-flash-tts`" + ` 和 [Vertex AI 文档](https://cloud.google.com/vertex-ai/docs)。
详情见 /home/alice/project/reports/tts_options_research.md:42。

- ✅ 第一条：跑一遍 ` + "`build-runner`" + ` 测试
- ❌ 第二条：温度范围 -5 到 10 度

` + "```go\nfunc main() { fmt.Println(\"hi\") }\n```" + `

| 模型 | 延迟 | 费用 | 结论 |
|---|---|---|---|
| A | 0.4s | $0.01 | 好 |
| B | 0.6s | $0.02 | 优 |
| C | 5.3s | $0.03 | 差 |
| D | 11s | $0.04 | 差 |
`
	got := CleanMarkdownForSpeech(md)
	for _, forbidden := range []string{"###", "**", "`", "https://", "/home/alice", "fmt.Println", "✅", "❌", "|"} {
		if strings.Contains(got, forbidden) {
			t.Errorf("cleaned output still contains %q:\n%s", forbidden, got)
		}
	}
	for _, want := range []string{
		"1. 实测结论。",
		"gemini 3.8 flash tts",
		"Vertex AI 文档",
		"tts_options_research.md",
		"build runner",
		"-5",
		"这里有一段 go 代码，略过朗读。",
		"这里有一个对比表格，具体数值可以看屏幕。",
	} {
		// Note: basename tts_options_research.md gets underscores normalized to spaces!
		if want == "tts_options_research.md" {
			want = "tts options research.md"
		}
		if !strings.Contains(got, want) {
			t.Errorf("cleaned output missing %q:\n%s", want, got)
		}
	}
}

func TestCleanMarkdownForSpeech_SmallTableLinearized(t *testing.T) {
	t.Parallel()
	md := `| Model | Latency |
|---|---|
| Flash | 0.4s |
| Pro | 0.6s |`
	got := CleanMarkdownForSpeech(md)
	if !strings.Contains(got, "Flash, Latency: 0.4s.") || !strings.Contains(got, "Pro, Latency: 0.6s.") {
		t.Errorf("unexpected small table linearization: %q", got)
	}
}

func TestCleanMarkdownForSpeech_Paths(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		in   string
		want string
	}{
		{
			name: "relative path in prose",
			in:   "see internal/server/voice/tts.go",
			want: "see tts.go",
		},
		{
			name: "deep relative path at start of line",
			in:   "a/b/c/d/e.go",
			want: "e.go",
		},
		{
			name: "parenthesized relative path with line range",
			in:   "fixed in (internal/server/voice/tts.go:42-50)",
			want: "fixed in (tts.go)",
		},
		{
			name: "backticked relative path",
			in:   "check `internal/server/voice/tts.go` now",
			want: "check tts.go now",
		},
		{
			name: "bold relative path with line and column",
			in:   "Modified **internal/server/voice/tts.go:42:10**",
			want: "Modified tts.go",
		},
		{
			name: "CJK-adjacent absolute path without space",
			in:   "详情见/home/alice/project/reports/tts.md",
			want: "详情见tts.md",
		},
		{
			name: "non-http URI is not partially mangled",
			in:   "copy gs://bucket/a/b/c/d.txt",
			want: "copy gs://bucket/a/b/c/d.txt",
		},
		{
			name: "two adjacent paths separated by one space",
			in:   "diff /a/b/c/first.go /d/e/f/second.go",
			want: "diff first.go second.go",
		},
		{
			name: "number-only slash run read as written",
			in:   "ratio 1/2/3/4 done",
			want: "ratio 1/2/3/4 done",
		},
		{
			name: "named leaf under number-only directories read as written",
			in:   "notes in 2026/12/15/notes",
			want: "notes in 2026/12/15/notes",
		},
		{
			name: "number-only leaf under named directories read as written",
			in:   "see build/out/logs/123 for it",
			want: "see build/out/logs/123 for it",
		},
		{
			name: "short slash tokens preserved",
			in:   "read/write on 2026/12/15 in foo/bar/baz.go",
			want: "read/write on 2026/12/15 in foo/bar/baz.go",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := CleanMarkdownForSpeech(tc.in); got != tc.want {
				t.Errorf("CleanMarkdownForSpeech(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestChunkSpeechText(t *testing.T) {
	t.Parallel()
	para1 := strings.Repeat("这是一个测试句子。", 30)              // 270 runes
	para2 := strings.Repeat("这是第二段测试内容。", 30)             // 300 runes
	longPara := strings.Repeat("超长段落需要按句子切分，不能把字切坏。", 30) // 570 runes
	text := para1 + "\n\n" + para2 + "\n\n" + longPara

	chunks := ChunkSpeechText(text, 320)
	if len(chunks) < 4 {
		t.Fatalf("expected >=4 chunks, got %d: %v", len(chunks), chunks)
	}
	for i, ch := range chunks {
		if !utf8.ValidString(ch) {
			t.Errorf("chunk %d invalid UTF-8", i)
		}
		if n := utf8.RuneCountInString(ch); n > 330 {
			t.Errorf("chunk %d too long: %d runes", i, n)
		}
	}
}
