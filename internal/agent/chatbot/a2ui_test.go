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

package chatbot

import (
	"strings"
	"testing"

	"amplio/internal/agent"
)

// The form note reaches a top-level chatbot when [chat] a2ui is on, and
// never a sub-agent.
func TestA2UISnippet(t *testing.T) {
	top := &agent.Config{SessionID: "chatty-bot"}
	if got := a2uiSnippet(&agent.Env{}, top); got != "" {
		t.Errorf("a2ui off: got %q, want no note", got)
	}
	if got := a2uiSnippet(&agent.Env{ChatA2UI: true}, &agent.Config{SessionID: "kid", ParentID: "chatty-bot"}); got != "" {
		t.Errorf("sub-agent: got %q, want no note", got)
	}
	got := a2uiSnippet(&agent.Env{ChatA2UI: true}, top)
	for _, want := range []string{"```a2ui", "ChoiceList", "a2ui-reply"} {
		if !strings.Contains(got, want) {
			t.Errorf("a2ui on: note lacks %q", want)
		}
	}
}
