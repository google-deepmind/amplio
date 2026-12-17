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

package config

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestDataDir_Default(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv(EnvDataDir, "")
	dir := DataDir()
	want := filepath.Join(home, ".amplio")
	if dir != want {
		t.Errorf("DataDir() = %q, want %q", dir, want)
	}
}

func TestDataDir_Override(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv(EnvDataDir, tmp)
	dir := DataDir()
	if dir != tmp {
		t.Errorf("DataDir() = %q, want %q", dir, tmp)
	}
}

// clearLayerEnv blanks every env var Resolve consults so a test starts from a
// clean slate regardless of the ambient environment.
func clearLayerEnv(t *testing.T) {
	t.Helper()
	for _, e := range []string{EnvSystemLLMHQ, EnvSystemLLMFast, EnvEmbedModel, EnvSkillDirs, EnvLessonSearch} {
		t.Setenv(e, "")
	}
}

func TestResolve_RequiredTiersMissing(t *testing.T) {
	clearLayerEnv(t)
	if _, err := Resolve(t.TempDir(), Overrides{}); err == nil {
		t.Fatal("expected error when system tiers are unset")
	}
}

func TestResolve_FlagBeatsEnv(t *testing.T) {
	clearLayerEnv(t)
	t.Setenv(EnvSystemLLMHQ, "env:hq")
	t.Setenv(EnvSystemLLMFast, "env:fast")
	cfg, err := Resolve(t.TempDir(), Overrides{SystemLLMHQ: "flag:hq", SystemLLMFast: "flag:fast"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.SystemLLMHQ != "flag:hq" || cfg.SystemLLMFast != "flag:fast" {
		t.Errorf("flag should win: hq=%q fast=%q", cfg.SystemLLMHQ, cfg.SystemLLMFast)
	}
}

func TestResolve_EnvBeatsConfig(t *testing.T) {
	clearLayerEnv(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "config.toml"),
		[]byte("system_llm_hq = \"cfg:hq\"\nsystem_llm_fast = \"cfg:fast\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvSystemLLMHQ, "env:hq")
	cfg, err := Resolve(dir, Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.SystemLLMHQ != "env:hq" { // env overrides file
		t.Errorf("env should beat config: hq=%q", cfg.SystemLLMHQ)
	}
	if cfg.SystemLLMFast != "cfg:fast" { // file used where env absent
		t.Errorf("config should apply where env absent: fast=%q", cfg.SystemLLMFast)
	}
}

func TestResolve_SkillDirsEnvPathList(t *testing.T) {
	clearLayerEnv(t)
	t.Setenv(EnvSystemLLMHQ, "x:hq")
	t.Setenv(EnvSystemLLMFast, "x:fast")
	t.Setenv(EnvSkillDirs, "/a"+string(os.PathListSeparator)+"/b")
	cfg, err := Resolve(t.TempDir(), Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	got := cfg.SkillDirs()
	if len(got) != 2 || got[0] != "/a" || got[1] != "/b" {
		t.Errorf("skill dirs from env path-list = %v, want [/a /b]", got)
	}
}

func TestResolve_SkillDirsFlagReplacesEnv(t *testing.T) {
	clearLayerEnv(t)
	t.Setenv(EnvSystemLLMHQ, "x:hq")
	t.Setenv(EnvSystemLLMFast, "x:fast")
	t.Setenv(EnvSkillDirs, "/from/env")
	cfg, err := Resolve(t.TempDir(), Overrides{SkillDirs: []string{"/from/flag"}, SkillDirsSet: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.SkillDirs(); len(got) != 1 || got[0] != "/from/flag" {
		t.Errorf("flag should replace env wholesale: %v", got)
	}
}

func TestReadGlobalAgentsMD_Missing(t *testing.T) {
	// Opt-in by file presence: a data dir without AGENTS.md is the common
	// case and must not error.
	tmp := t.TempDir()
	t.Setenv(EnvDataDir, tmp)
	got, err := ReadGlobalAgentsMD()
	if err != nil || got != "" {
		t.Errorf("got %q, err %v", got, err)
	}
}

func TestReadGlobalAgentsMD_Exists(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv(EnvDataDir, tmp)
	if err := os.WriteFile(filepath.Join(tmp, "AGENTS.md"),
		[]byte("  instructions here  \n\n"), 0o600); err != nil { //nolint:gosec // test file
		t.Fatal(err)
	}
	// Verifies surrounding whitespace + trailing blank lines are trimmed so
	// they don't pollute the agent's context.
	got, err := ReadGlobalAgentsMD()
	if err != nil || got != "instructions here" {
		t.Errorf("got %q, err %v", got, err)
	}
}

func TestGlobalAgentsMDPath_UsesDataDir(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv(EnvDataDir, tmp)
	want := filepath.Join(tmp, "AGENTS.md")
	if got := GlobalAgentsMDPath(); got != want {
		t.Errorf("got %q; want %q", got, want)
	}
}

func TestCombineAgentsMD(t *testing.T) {
	cases := []struct {
		name              string
		gContent, gPath   string
		wsContent, wsPath string
		want              string
	}{
		{
			name:     "both",
			gContent: "global rule", gPath: "/g.md",
			wsContent: "ws rule", wsPath: "/ws.md",
			want: "## /g.md\n\nglobal rule\n\n## /ws.md\n\nws rule",
		},
		{
			name:     "global only",
			gContent: "global rule", gPath: "/g.md",
			want: "## /g.md\n\nglobal rule",
		},
		{
			name:      "workspace only",
			wsContent: "ws rule", wsPath: "/ws.md",
			want: "## /ws.md\n\nws rule",
		},
		{
			name: "both empty",
			want: "",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := CombineAgentsMD(c.gContent, c.gPath, c.wsContent, c.wsPath)
			if got != c.want {
				t.Errorf("got %q; want %q", got, c.want)
			}
		})
	}
}

func TestSetDataDir_TakesPrecedence(t *testing.T) {
	t.Cleanup(func() { dataDirOverride = "" })
	pinned := t.TempDir()
	t.Setenv(EnvDataDir, t.TempDir()) // env is set but override must win
	SetDataDir(pinned)
	if got := DataDir(); got != pinned {
		t.Errorf("DataDir() = %q, want pinned %q", got, pinned)
	}
}

func TestLoad_NoFile_Defaults(t *testing.T) {
	dir := t.TempDir()
	cfg, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	// Default is build-tag-dependent (localhost in OSS, 0.0.0.0 internal), so
	// assert against the same var the default is sourced from.
	if cfg.Listen != DefaultListen {
		t.Errorf("Listen = %q, want default %q", cfg.Listen, DefaultListen)
	}
	if want := filepath.Join(dir, "amplio.db"); cfg.DB != want {
		t.Errorf("DB = %q, want %q", cfg.DB, want)
	}
}

func TestLoad_PartialOverridePreservesDefaults(t *testing.T) {
	dir := t.TempDir()
	content := "listen = \"127.0.0.1:9000\"\n[run]\nllms = [\"vertex:model-x\", \"vertex:model-y\"]\n"
	if err := os.WriteFile(ConfigPath(dir), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen != "127.0.0.1:9000" {
		t.Errorf("Listen = %q, want override", cfg.Listen)
	}
	if cfg.DefaultLLM() != "vertex:model-x" {
		t.Errorf("DefaultLLM() = %q, want first of llms", cfg.DefaultLLM())
	}
	if len(cfg.Run.LLMs) != 2 {
		t.Errorf("LLMs = %v, want 2 entries", cfg.Run.LLMs)
	}
	// Keys the file omits keep their defaults.
	if want := filepath.Join(dir, "amplio.db"); cfg.DB != want {
		t.Errorf("DB = %q, want default %q", cfg.DB, want)
	}
}

func TestLoad_SystemLLMsAreTopLevel(t *testing.T) {
	dir := t.TempDir()
	content := "system_llm_hq = \"vertex:hq\"\nsystem_llm_fast = \"vertex:fast\"\n[run]\nllms = [\"vertex:agent\"]\n"
	if err := os.WriteFile(ConfigPath(dir), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.SystemLLMHQ != "vertex:hq" {
		t.Errorf("SystemLLMHQ = %q, want top-level value", cfg.SystemLLMHQ)
	}
	if cfg.SystemLLMFast != "vertex:fast" {
		t.Errorf("SystemLLMFast = %q, want top-level value", cfg.SystemLLMFast)
	}
	if cfg.DefaultLLM() != "vertex:agent" {
		t.Errorf("DefaultLLM() = %q, want [run] value", cfg.DefaultLLM())
	}
}

func TestLoad_ExplicitDB(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(ConfigPath(dir), []byte("db = \"/custom/x.db\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DB != "/custom/x.db" {
		t.Errorf("DB = %q, want explicit", cfg.DB)
	}
}

func TestLoad_BadTOML(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(ConfigPath(dir), []byte("listen = = nope"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(dir); err == nil {
		t.Error("expected error for malformed TOML")
	}
}

// TestLoad_WarnsWhenConfigMissing: a missing file and a missing key otherwise
// produce the same "missing required config" error, which sends people looking
// for a typo in a file that isn't there — the usual cause being a data dir that
// isn't the one they are editing.
func TestLoad_WarnsWhenConfigMissing(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(prev)

	dir := t.TempDir() // no config.toml in it
	if _, err := Load(dir); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := buf.String(); !strings.Contains(got, "no config file") ||
		!strings.Contains(got, filepath.Join(dir, "config.toml")) {
		t.Errorf("log = %q, want a warning naming the path it looked at", got)
	}

	// A file that IS there must not warn.
	buf.Reset()
	if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte("listen = \"x\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(dir); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := buf.String(); strings.Contains(got, "no config file") {
		t.Errorf("warned about a config file that exists: %q", got)
	}
}

func TestExpandTilde(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home dir")
	}
	for _, tc := range []struct{ in, want string }{
		{"~", home},
		{"~/", home},
		{"~/.amplio-test", filepath.Join(home, ".amplio-test")},
		{"~/a/b", filepath.Join(home, "a/b")},
		// Not ours to resolve: another user's home, and a tilde that is not
		// leading, are left exactly as written.
		{"~someone/x", "~someone/x"},
		{"/abs/~/x", "/abs/~/x"},
		{"./~", "./~"},
		{"relative/path", "relative/path"},
		{"/absolute/path", "/absolute/path"},
		{"", ""},
	} {
		if got := expandTilde(tc.in); got != tc.want {
			t.Errorf("expandTilde(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// TestDataDir_ExpandsTilde: the failure this prevents is silent — an unexpanded
// "~/x" is a valid RELATIVE path, so amplio would create a directory literally
// named "~" and then report every error with the tilde still in it, reading
// exactly like the path the operator meant.
func TestDataDir_ExpandsTilde(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv(EnvDataDir, "")
	SetDataDir("~/.amplio-tilde-test")
	defer SetDataDir("")
	if got, want := DataDir(), filepath.Join(home, ".amplio-tilde-test"); got != want {
		t.Errorf("DataDir() = %q, want %q", got, want)
	}

	// …and via the environment, which is where it actually bites: env files,
	// systemd units and container envs never involve a shell.
	SetDataDir("")
	t.Setenv(EnvDataDir, "~/.amplio-tilde-env")
	if got, want := DataDir(), filepath.Join(home, ".amplio-tilde-env"); got != want {
		t.Errorf("DataDir() from env = %q, want %q", got, want)
	}
}

func TestLoad_ExpandsTildeInPaths(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home dir")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "config.toml"),
		[]byte("db = \"~/amplio-tilde.db\"\n\n[skills]\ndirs = [\"~/skills\", \"/abs/skills\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(home, "amplio-tilde.db"); cfg.DB != want {
		t.Errorf("db = %q, want %q", cfg.DB, want)
	}
	if want := filepath.Join(home, "skills"); cfg.Skills.Dirs[0] != want {
		t.Errorf("skills.dirs[0] = %q, want %q", cfg.Skills.Dirs[0], want)
	}
	if cfg.Skills.Dirs[1] != "/abs/skills" {
		t.Errorf("skills.dirs[1] = %q, want it untouched", cfg.Skills.Dirs[1])
	}
}

// [skills] initial / pinned: parsed, pinned paths tilde-expanded, initial
// defaulting to DefaultSkillsInitial when omitted and honoring an explicit 0.
func TestLoad_SkillsInitialAndPinned(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home dir")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "config.toml"),
		[]byte("[skills]\ndirs = [\"~/mine\"]\ninitial = 0\npinned = [\"~/mine\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.SkillsInitial(); got != 0 {
		t.Errorf("SkillsInitial = %d, want the explicit 0", got)
	}
	if want := filepath.Join(home, "mine"); len(cfg.Skills.Pinned) != 1 || cfg.Skills.Pinned[0] != want {
		t.Errorf("skills.pinned = %v, want [%s]", cfg.Skills.Pinned, want)
	}

	if got := (Config{}).SkillsInitial(); got != DefaultSkillsInitial {
		t.Errorf("omitted initial = %d, want %d", got, DefaultSkillsInitial)
	}
	neg := -3
	if got := (Config{Skills: SkillsConfig{Initial: &neg}}).SkillsInitial(); got != 0 {
		t.Errorf("negative initial = %d, want 0", got)
	}
}

// Lesson search: default on, and every layer able to turn it off.
func TestResolve_LessonSearchLayers(t *testing.T) {
	ptr := func(b bool) *bool { return &b }
	write := func(t *testing.T, body string) string {
		t.Helper()
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	const tiers = "system_llm_hq = \"cfg:hq\"\nsystem_llm_fast = \"cfg:fast\"\n"

	for _, tc := range []struct {
		name string
		body string
		env  string
		flag *bool
		want bool
	}{
		{"default is on", tiers, "", nil, true},
		{"config off", tiers + "[lessons]\nsearch = false\n", "", nil, false},
		{"config on", tiers + "[lessons]\nsearch = true\n", "", nil, true},
		{"env beats config", tiers + "[lessons]\nsearch = true\n", "0", nil, false},
		{"empty env reads as unset", tiers + "[lessons]\nsearch = false\n", "", nil, false},
		{"flag beats env", tiers, "false", ptr(true), true},
		{"flag off", tiers, "", ptr(false), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearLayerEnv(t)
			if tc.env != "" {
				t.Setenv(EnvLessonSearch, tc.env)
			}
			cfg, err := Resolve(write(t, tc.body), Overrides{LessonSearch: tc.flag})
			if err != nil {
				t.Fatal(err)
			}
			if got := cfg.LessonSearchEnabled(); got != tc.want {
				t.Errorf("LessonSearchEnabled() = %v, want %v", got, tc.want)
			}
		})
	}
}

// A typo in the env var must not silently re-enable lesson recall: the whole
// point of the switch is a run guaranteed not to read other runs' lessons.
func TestResolve_LessonSearchRejectsGarbageEnv(t *testing.T) {
	clearLayerEnv(t)
	t.Setenv(EnvSystemLLMHQ, "x:hq")
	t.Setenv(EnvSystemLLMFast, "x:fast")
	t.Setenv(EnvLessonSearch, "flase")
	_, err := Resolve(t.TempDir(), Overrides{})
	if err == nil {
		t.Fatal("expected an error for an unparseable AMPLIO_LESSON_SEARCH")
	}
	if !strings.Contains(err.Error(), EnvLessonSearch) {
		t.Errorf("error should name the variable: %v", err)
	}
}

// "local" and "none" are ordinary values at every layer; only an unset key
// takes the build's default.
func TestResolve_EmbedModelValues(t *testing.T) {
	for _, v := range []string{EmbedModelLocal, EmbedModelNone, "gemini:gemini-embedding-001"} {
		clearLayerEnv(t)
		t.Setenv(EnvEmbedModel, v)
		cfg, err := Resolve(t.TempDir(), Overrides{SystemLLMHQ: "x:hq", SystemLLMFast: "x:fast"})
		if err != nil {
			t.Fatal(err)
		}
		if got := cfg.EmbedModelOrDefault(); got != v {
			t.Errorf("$%s=%q resolved to %q", EnvEmbedModel, v, got)
		}
	}
}

// [verify]: max_rounds defaults to 3 when omitted, an explicit 0 means
// unbounded, a negative one is refused; model defaults to "" (the verified
// agent's own).
func TestVerifyDefaults(t *testing.T) {
	clearLayerEnv(t)
	if d := (Config{}).VerifyDefaults(); d != (VerifyDefaults{MaxRounds: DefaultVerifyMaxRounds}) || DefaultVerifyMaxRounds != 3 {
		t.Errorf("omitted [verify] = %+v", d)
	}
	for _, c := range []struct {
		toml string
		want VerifyDefaults
		err  bool
	}{
		{"[verify]\nmodel = \"vertex-claude:judge\"\nmax_rounds = 5\n", VerifyDefaults{Model: "vertex-claude:judge", MaxRounds: 5}, false},
		{"[verify]\nmax_rounds = 0\n", VerifyDefaults{MaxRounds: 0}, false},
		{"[verify]\nmax_rounds = -1\n", VerifyDefaults{}, true},
	} {
		dir := t.TempDir()
		if err := os.WriteFile(ConfigPath(dir), []byte(c.toml), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := Resolve(dir, Overrides{SystemLLMHQ: "x:hq", SystemLLMFast: "x:fast"})
		if (err != nil) != c.err {
			t.Errorf("%q: err = %v, want error %v", c.toml, err, c.err)
			continue
		}
		if err == nil && cfg.VerifyDefaults() != c.want {
			t.Errorf("%q: defaults = %+v, want %+v", c.toml, cfg.VerifyDefaults(), c.want)
		}
	}
}

func TestLoopExpiry(t *testing.T) {
	for raw, want := range map[string]string{"": "168h0m0s", "36h": "36h0m0s", "2d": "48h0m0s", "never": "never"} {
		d, never, err := Config{Loop: LoopConfig{Expiry: raw}}.LoopExpiry()
		got := d.String()
		if never {
			got = "never"
		}
		if err != nil || got != want {
			t.Errorf("expiry %q = %s, %v; want %s", raw, got, err, want)
		}
	}
	for _, bad := range []string{"soon", "0s", "-1h", "forever"} {
		if _, _, err := (Config{Loop: LoopConfig{Expiry: bad}}).LoopExpiry(); err == nil {
			t.Errorf("expiry %q accepted", bad)
		}
	}
	// A bad value fails at startup, not when someone first opens the loop form.
	clearLayerEnv(t)
	dir := t.TempDir()
	if err := os.WriteFile(ConfigPath(dir), []byte("[loop]\nexpiry = \"a week\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Resolve(dir, Overrides{SystemLLMHQ: "x:hq", SystemLLMFast: "x:fast"}); err == nil || !strings.Contains(err.Error(), "[loop] expiry") {
		t.Errorf("Resolve with a bad [loop] expiry = %v", err)
	}
}

// [chat] a2ui is on unless the file turns it off.
func TestLoad_ChatA2UI(t *testing.T) {
	dir := t.TempDir()
	if cfg, err := Load(dir); err != nil || !cfg.Chat.A2UIEnabled() {
		t.Fatalf("no file: A2UIEnabled = %v, %v; want on", cfg.Chat.A2UIEnabled(), err)
	}
	for body, want := range map[string]bool{"[chat]\na2ui = false\n": false, "[chat]\na2ui = true\n": true, "[chat]\n": true} {
		if err := os.WriteFile(ConfigPath(dir), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if cfg, err := Load(dir); err != nil || cfg.Chat.A2UIEnabled() != want {
			t.Errorf("%q: A2UIEnabled = %v, %v; want %v", body, cfg.Chat.A2UIEnabled(), err, want)
		}
	}
}

// [agent] require_conclude is off unless the file turns it on.
func TestLoad_AgentRequireConclude(t *testing.T) {
	dir := t.TempDir()
	if cfg, err := Load(dir); err != nil || cfg.Agent.RequireConclude {
		t.Fatalf("no file: RequireConclude = %v, %v; want off", cfg.Agent.RequireConclude, err)
	}
	if err := os.WriteFile(ConfigPath(dir), []byte("[agent]\nrequire_conclude = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if cfg, err := Load(dir); err != nil || !cfg.Agent.RequireConclude {
		t.Errorf("[agent] require_conclude = true: RequireConclude = %v, %v", cfg.Agent.RequireConclude, err)
	}
}

func TestVoiceResolved(t *testing.T) {
	clearLayerEnv(t)
	t.Setenv("VERTEXAI_PROJECT", "")

	// Omitted [voice] → disabled, no error.
	v, err := (Config{}).VoiceResolved()
	if err != nil || v.Enabled {
		t.Fatalf("empty config: got (%+v, %v), want disabled", v, err)
	}

	// Project alone auto-enables with sensible defaults.
	dir := t.TempDir()
	tomlBody := `
[voice]
project = "demo-proj"
languages = ["cmn-Hans-CN", "en-US", "en-US", " "]
vocabulary = ["Amplio", "WebSocket", "Amplio"]
`
	if err := os.WriteFile(ConfigPath(dir), []byte(tomlBody), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Resolve(dir, Overrides{SystemLLMHQ: "x:hq", SystemLLMFast: "x:fast"})
	if err != nil {
		t.Fatalf("Resolve valid [voice]: %v", err)
	}
	v, err = cfg.VoiceResolved()
	if err != nil {
		t.Fatalf("VoiceResolved: %v", err)
	}
	if !v.Enabled || v.Project != "demo-proj" || v.Location != DefaultVoiceLocation ||
		v.Model != DefaultVoiceModel || v.LiveModel != DefaultVoiceLiveModel ||
		v.Mode != DefaultVoiceMode {
		t.Errorf("unexpected defaults: %+v", v)
	}
	if len(v.Languages) != 2 || v.Languages[0] != "cmn-Hans-CN" || v.Languages[1] != "en-US" {
		t.Errorf("languages = %v, want [cmn-Hans-CN en-US]", v.Languages)
	}
	if len(v.Vocabulary) != 2 || v.Vocabulary[0] != "Amplio" || v.Vocabulary[1] != "WebSocket" {
		t.Errorf("vocabulary = %v, want [Amplio WebSocket]", v.Vocabulary)
	}

	// enabled = false disables even when project is set.
	f := false
	v, err = (Config{Voice: VoiceConfig{Enabled: &f, Project: "demo-proj"}}).VoiceResolved()
	if err != nil || v.Enabled {
		t.Errorf("enabled=false: got (%+v, %v), want disabled", v, err)
	}

	// live_model = "none" turns off live streaming while keeping unary.
	v, err = (Config{Voice: VoiceConfig{Project: "demo-proj", LiveModel: "none", Mode: "VERBATIM"}}).VoiceResolved()
	if err != nil || v.LiveModel != "" || v.Mode != "verbatim" {
		t.Errorf("live_model=none: got (%+v, %v)", v, err)
	}

	// enabled = true without project falls back to VERTEXAI_PROJECT, else errors.
	tr := true
	if _, err := (Config{Voice: VoiceConfig{Enabled: &tr}}).VoiceResolved(); err == nil {
		t.Error("enabled=true with no project should fail")
	}
	t.Setenv("VERTEXAI_PROJECT", "env-proj")
	v, err = (Config{Voice: VoiceConfig{Enabled: &tr}}).VoiceResolved()
	if err != nil || !v.Enabled || v.Project != "env-proj" {
		t.Errorf("env fallback: got (%+v, %v)", v, err)
	}

	// Bad mode fails fast in Resolve.
	dirBad := t.TempDir()
	if err := os.WriteFile(ConfigPath(dirBad), []byte("[voice]\nproject = \"p\"\nmode = \"fancy\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Resolve(dirBad, Overrides{SystemLLMHQ: "x:hq", SystemLLMFast: "x:fast"}); err == nil || !strings.Contains(err.Error(), "[voice] mode") {
		t.Errorf("bad [voice] mode: got %v", err)
	}

	// [voice.tts] defaults and explicit overrides.
	v, err = (Config{Voice: VoiceConfig{
		Project: "demo-proj",
		TTS:     VoiceTTSConfig{Enabled: &tr},
	}}).VoiceResolved()
	if err != nil {
		t.Fatalf("VoiceResolved with TTS: %v", err)
	}
	if !v.TTS.Enabled || v.TTS.Location != DefaultVoiceLocation ||
		v.TTS.Model != DefaultVoiceTTSModel || v.TTS.Voice != DefaultVoiceTTSVoice ||
		v.TTS.Style != DefaultVoiceTTSStyle || v.TTS.BriefModel != DefaultVoiceTTSBriefModel ||
		v.TTS.BriefLocation != DefaultVoiceTTSBriefLoc {
		t.Errorf("unexpected TTS defaults: %+v", v.TTS)
	}

	// Setting model or voice implicitly enables TTS; "none" disables style & brief.
	v, err = (Config{Voice: VoiceConfig{
		Project: "demo-proj",
		TTS:     VoiceTTSConfig{Voice: "zh-cn-concierge-1", Style: "none", BriefModel: "none"},
	}}).VoiceResolved()
	if err != nil || !v.TTS.Enabled || v.TTS.Voice != "zh-cn-concierge-1" || v.TTS.Style != "" || v.TTS.BriefModel != "" {
		t.Errorf("TTS overrides: got (%+v, %v)", v.TTS, err)
	}

	// [voice.tts] enabled = false disables even if voice is set.
	v, err = (Config{Voice: VoiceConfig{
		Project: "demo-proj",
		TTS:     VoiceTTSConfig{Enabled: &f, Voice: "Sulafat"},
	}}).VoiceResolved()
	if err != nil || v.TTS.Enabled {
		t.Errorf("TTS enabled=false: got (%+v, %v)", v.TTS, err)
	}

	// [voice.tts] configured without [voice] fails fast rather than being silently ignored.
	for _, tc := range []struct {
		name string
		tts  VoiceTTSConfig
	}{
		{"explicit enabled", VoiceTTSConfig{Enabled: &tr}},
		{"implicit voice", VoiceTTSConfig{Voice: "Sulafat"}},
		{"implicit model", VoiceTTSConfig{Model: DefaultVoiceTTSModel}},
	} {
		if _, err := (Config{Voice: VoiceConfig{TTS: tc.tts}}).VoiceResolved(); err == nil || !strings.Contains(err.Error(), "[voice.tts]") {
			t.Errorf("%s without [voice]: got err=%v, want [voice.tts] error", tc.name, err)
		}
	}

	// Explicitly disabling [voice] turns off everything without erroring on leftover [voice.tts].
	v, err = (Config{Voice: VoiceConfig{
		Enabled: &f,
		Project: "demo-proj",
		TTS:     VoiceTTSConfig{Enabled: &tr},
	}}).VoiceResolved()
	if err != nil || v.Enabled || v.TTS.Enabled {
		t.Errorf("voice enabled=false with tts enabled=true: got (%+v, %v), want disabled", v, err)
	}
}

// Config is imported nearly everywhere, so it takes the voice defaults from the
// voicedefaults leaf rather than importing internal/voice and its Vertex AI and
// WebSocket dependencies.
func TestConfigDoesNotImportVoice(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	banned := []byte(strconv.Quote("amplio/internal/voice"))
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(src, banned) {
			t.Errorf("%s imports amplio/internal/voice; use amplio/internal/voice/voicedefaults", name)
		}
	}
}
