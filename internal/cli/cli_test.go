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

package cli

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const absent = "amplio-definitely-not-a-real-binary-xyz"

func TestAvailable(t *testing.T) {
	if !(Tool{Name: "sh"}).Available() {
		t.Error("expected sh to be available")
	}
	if (Tool{Name: absent}).Available() {
		t.Error("expected a bogus command to be unavailable")
	}
	// An absolute path is checked directly (LookPath honors slash).
	if !(Tool{Name: "/bin/sh"}).Available() {
		t.Error("expected /bin/sh to be available via direct path check")
	}
}

func TestBindPaths(t *testing.T) {
	orig := os.Getenv("PATH")
	t.Cleanup(func() { _ = os.Setenv("PATH", orig) })
	sep := string(os.PathListSeparator)

	BindPaths(nil)
	if os.Getenv("PATH") != orig {
		t.Error("BindPaths(nil) should be a no-op")
	}
	BindPaths([]string{""})
	if os.Getenv("PATH") != orig {
		t.Error("BindPaths with only empty entries should be a no-op")
	}

	// Appended after the existing PATH, in order, so a bound dir can never
	// shadow an installed command.
	_ = os.Setenv("PATH", "/usr/bin"+sep+"/bin")
	BindPaths([]string{"/zzz-a", "", "/zzz-b", "/zzz-a/"})
	if got, want := os.Getenv("PATH"), "/usr/bin"+sep+"/bin"+sep+"/zzz-a"+sep+"/zzz-b"; got != want {
		t.Errorf("BindPaths([/zzz-a, \"\", /zzz-b, /zzz-a/]) with PATH=/usr/bin:/bin: PATH = %q, want %q", got, want)
	}

	// A bound dir already on PATH (say, inherited at the front from a parent
	// that prepended it) moves to the end; other entries, empty ones included,
	// keep their order.
	_ = os.Setenv("PATH", "/zzz-a/"+sep+"/usr/bin"+sep+sep+"/bin"+sep+"/zzz-a")
	BindPaths([]string{"/zzz-a"})
	if got, want := os.Getenv("PATH"), "/usr/bin"+sep+sep+"/bin"+sep+"/zzz-a"; got != want {
		t.Errorf("BindPaths([/zzz-a]) with /zzz-a already on PATH: PATH = %q, want %q", got, want)
	}

	_ = os.Setenv("PATH", "")
	BindPaths([]string{"/zzz-a"})
	if got := os.Getenv("PATH"); got != "/zzz-a" {
		t.Errorf("BindPaths([/zzz-a]) with empty PATH: PATH = %q, want %q", got, "/zzz-a")
	}
}

func TestBindPathsDoesNotShadow(t *testing.T) {
	orig := os.Getenv("PATH")
	t.Cleanup(func() { _ = os.Setenv("PATH", orig) })

	// A bound dir that answers every name (as a locked BinFS mount does) must
	// not take over a command found earlier on PATH.
	sys, bound := t.TempDir(), t.TempDir()
	for _, f := range []string{filepath.Join(sys, "tool"), filepath.Join(bound, "tool"), filepath.Join(bound, "only-bound")} {
		if err := os.WriteFile(f, []byte("#!/bin/sh\n"), 0o700); err != nil { //nolint:gosec // LookPath needs the exec bit
			t.Fatal(err)
		}
	}
	_ = os.Setenv("PATH", sys)
	BindPaths([]string{bound})
	if got, err := exec.LookPath("tool"); err != nil || got != filepath.Join(sys, "tool") {
		t.Errorf("after BindPaths, LookPath(tool) = %q, %v; want %q", got, err, filepath.Join(sys, "tool"))
	}
	if got, err := exec.LookPath("only-bound"); err != nil || got != filepath.Join(bound, "only-bound") {
		t.Errorf("after BindPaths, LookPath(only-bound) = %q, %v; want %q", got, err, filepath.Join(bound, "only-bound"))
	}
}

func TestWarnBoundDirsNoCheck(t *testing.T) {
	orig := checkBoundDir
	t.Cleanup(func() { checkBoundDir = orig })
	checkBoundDir = nil
	var buf bytes.Buffer
	WarnBoundDirs(&buf, []string{t.TempDir()})
	if buf.Len() != 0 {
		t.Errorf("WarnBoundDirs with no check installed wrote %q, want \"\"", buf.String())
	}
}

func TestBootstrapSnippet(t *testing.T) {
	tools := []Tool{
		{Name: "sh", Snippet: "run a shell\n  sh -c 'echo hi'"},
		{Name: absent, Snippet: "should not appear"},
	}
	out := BootstrapSnippet(tools)
	if !strings.Contains(out, "**sh**") || !strings.Contains(out, "run a shell") {
		t.Errorf("expected available tool block; got:\n%s", out)
	}
	if strings.Contains(out, absent) || strings.Contains(out, "should not appear") {
		t.Errorf("unavailable tool leaked into snippet:\n%s", out)
	}

	if BootstrapSnippet([]Tool{{Name: absent, Snippet: "x"}}) != "" {
		t.Error("expected empty snippet when no tool is available")
	}
	if BootstrapSnippet(nil) != "" {
		t.Error("expected empty snippet for nil tools")
	}
}

func TestPrintStatus(t *testing.T) {
	var buf bytes.Buffer
	PrintStatus(&buf, []Tool{
		{Name: "sh"},
		{Name: absent, InstallHint: "install the thing"},
	})
	out := buf.String()

	if !strings.Contains(out, "✓ sh") || !strings.Contains(out, "available") {
		t.Errorf("expected available tool line; got:\n%s", out)
	}
	if !strings.Contains(out, "✗ "+absent) || !strings.Contains(out, "not found — install the thing") {
		t.Errorf("expected missing tool line with hint; got:\n%s", out)
	}
	// A bytes.Buffer is not a TTY, so no ANSI color should be emitted.
	if strings.Contains(out, "\x1b[") {
		t.Errorf("did not expect ANSI color for non-TTY writer; got:\n%q", out)
	}
}
