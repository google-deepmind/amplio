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

package anchor

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/crypto/blake2b"
)

// ViewID describes the entire displayed range [start, end) of a text file.
// The endpoints locate it after a line shift. The digest checks the path and
// every byte in the range, including whitespace and the final line terminator.
func ViewID(path, content string, lines, anchors []string, start, end int) string {
	if start < 0 || start >= end || end > len(lines) || len(lines) != len(anchors) {
		return ""
	}
	first, last := anchors[start], anchors[end-1]
	if uniqueLine(anchors, first) < 0 && uniqueLine(anchors, last) < 0 {
		return ""
	}
	prefix := fmt.Sprintf("%s:%s:%d:", first, last, end-start)
	return checkedID(prefix, path, content, lines, start, end)
}

// A repeated block could leave an unrelated copy behind after an edit.
// Require unique bytes both when issuing the ID and when resolving it.
func checkedID(prefix, path, content string, lines []string, start, end int) string {
	raw := strings.Join(lines[start:end], "\n")
	if end < len(lines) || strings.HasSuffix(content, "\n") {
		raw += "\n"
	}
	if strings.Index(content, raw) != strings.LastIndex(content, raw) {
		return ""
	}
	sum := blake2b.Sum256([]byte(prefix + path + "\x00" + raw))
	return fmt.Sprintf("%s%x", prefix, sum)
}

func uniqueLine(anchors []string, hash string) int {
	i := slices.Index(anchors, hash)
	if i < 0 || slices.Contains(anchors[i+1:], hash) {
		return -1
	}
	return i
}

// ResolveView returns the inclusive line indices for a complete, unchanged
// view. A neighboring edit can invalidate one endpoint. Either can propose
// a range, but neither is sufficient without a byte-for-byte fingerprint.
func ResolveView(id, path, content string, lines, anchors []string) (int, int, bool) {
	parts := strings.SplitN(id, ":", 4)
	if len(parts) != 4 || len(parts[0]) != HashHexLen || len(parts[1]) != HashHexLen || len(parts[3]) != blake2b.Size256*2 || len(lines) != len(anchors) {
		return 0, 0, false
	}
	n, err := strconv.Atoi(parts[2])
	if err != nil || n <= 0 || n > len(lines) {
		return 0, 0, false
	}
	prefix := strings.TrimSuffix(id, parts[3])
	for _, start := range []int{uniqueLine(anchors, parts[0]), uniqueLine(anchors, parts[1]) - n + 1} {
		if start >= 0 && start <= len(lines)-n && checkedID(prefix, path, content, lines, start, start+n) == id {
			return start, start + n - 1, true
		}
	}
	return 0, 0, false
}
