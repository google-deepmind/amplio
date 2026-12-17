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
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"amplio/internal/util"
	"amplio/internal/voice/voicedefaults"

	"github.com/pelletier/go-toml/v2"
)

// Config is the persistent server/runtime configuration, loaded from
// <data-dir>/config.toml. Go is the single source of truth: DefaultConfig holds
// the fallback values and the TOML file overrides only the keys it sets.
type Config struct {
	Listen        string      `toml:"listen"`          // HTTP bind address for `serve`
	DB            string      `toml:"db"`              // sqlite path; defaults to <data-dir>/amplio.db
	Token         string      `toml:"token"`           // web auth token; random per `serve` when empty
	SystemLLMHQ   string      `toml:"system_llm_hq"`   // observer phase summaries / reports (server-level)
	SystemLLMFast string      `toml:"system_llm_fast"` // observer step summaries (server-level)
	EmbedModel    string      `toml:"embed_model"`     // recall embedder: "<backend>:<model>", "local" or "none"
	Run           RunDefaults `toml:"run"`             // defaults applied to new runs
	// Bridge names LLM bridge endpoints, so a spec can say WHICH link
	// (bridge{endpoint=corp}:model) instead of repeating where it is and which
	// variable holds its token. Read at startup like everything else here:
	// moving a bridge means editing this and restarting, which is the right
	// trade for something that changes rarely.
	Bridge map[string]BridgeEndpoint `toml:"bridge"`
	// LendLLM is the bind address for the LLM lending listener, e.g.
	// "127.0.0.1:26760". Empty (the default) disables lending entirely.
	//
	// A SEPARATE listener, not a route on the main one.
	LendLLM string `toml:"lend_llm"`
	// LendLLMTokenEnv names the variable holding the bearer token the lending
	// listener requires. Its own secret.
	LendLLMTokenEnv string        `toml:"lend_llm_token_env"`
	Skills          SkillsConfig  `toml:"skills"`  // skill corpus sources
	Lessons         LessonsConfig `toml:"lessons"` // lesson corpus policy
	Verify          VerifyConfig  `toml:"verify"`  // defaults for verified conclusions
	// ResponseRewrite optionally restates a chatbot's conclusion messages in
	// plainer prose, shown alongside the original in the UI. Opt-in per model:
	// an empty For list (or an absent block) disables it entirely.
	ResponseRewrite ResponseRewrite `toml:"response_rewrite"`
	// Loop holds the defaults the loop form fills in (see LoopConfig).
	Loop LoopConfig `toml:"loop"`
	// Agent holds settings for how agents behave (see AgentConfig).
	Agent AgentConfig `toml:"agent"`
	// Voice configures Vertex AI speech-to-text dictation and optional
	// text-to-speech playback in the web UI. Opt-in: leaving [voice] unset
	// disables voice features completely.
	Voice VoiceConfig `toml:"voice"`
	// Chat holds features of the operator chat (see ChatConfig).
	Chat ChatConfig `toml:"chat"`
	// AmplioBinPaths are directories appended to $PATH at startup so amplio's
	// shipped 1p CLI tools (e.g. web_search) resolve by bare name for both our
	// probes and the agent's bash subprocesses. Omitted → the built-in default;
	// explicit empty list → none.
	AmplioBinPaths []string `toml:"amplio_bin_paths"`
}

// BridgeEndpoint is one [bridge.<name>] section: how to reach a bridge. What to
// ASK IT FOR stays in the spec — this table is only ever about the link.
// ResponseRewrite configures the conclusion-message rewriter.
//
// Opt-in is per MODEL rather than per run or globally: whether a plainer
// restatement helps depends on who writes the original, and an operator who
// picks a model is the one who knows. For lists the models whose runs get it.
type ResponseRewrite struct {
	// Model is the spec that does the rewriting. Required when For is non-empty:
	// a rewrite the operator did not choose the model for is worse than a config
	// error, so this fails at startup rather than defaulting to a system tier.
	Model string `toml:"model"`
	// For names the RUN models that opt in. An entry matches a run whose spec is
	// equal to it, or whose nickname or short label is — the same three ways a
	// bridge handle names a model, so "opus-5 · xhigh" works and there is no
	// second naming scheme to learn. No wildcards.
	For []string `toml:"for"`
	// Prompt replaces the built-in rewrite prompt wholesale. Plain text, no
	// templating: it becomes the system prompt, and the message being rewritten
	// is the only user turn.
	Prompt string `toml:"prompt"`
}

type BridgeEndpoint struct {
	URL         string `toml:"url"`          // https://host:port, http://…, or unix:///path
	TokenEnv    string `toml:"token_env"`    // variable holding the bearer token
	IdleTimeout string `toml:"idle_timeout"` // default for this link; a spec may override
}

// SkillsConfig is the [skills] section: where to scan for SKILL.md files.
type SkillsConfig struct {
	// Dirs are skill source directories, layered in order (last-wins on
	// same-named skills). Omitted → the built-in default; an explicit empty list
	// → skills disabled. See Config.SkillDirs.
	Dirs    []string `toml:"dirs"`
	Blocked []string `toml:"blocked"` // skill names to exclude from all sources
	// Initial is how many skills, ranked by relevance to the task, are listed
	// at session start (in addition to pinned ones). Omitted (nil) →
	// DefaultSkillsInitial; 0 lists none. A pointer so an absent key is
	// distinguishable from an explicit 0. See Config.SkillsInitial.
	Initial *int `toml:"initial"`
	// Pinned are skill source directories (entries of Dirs) whose skills are
	// ALWAYS listed at session start, regardless of relevance and outside the
	// Initial count. For a small, domain-specific skill set the operator wants
	// every agent to know about.
	Pinned []string `toml:"pinned"`
}

// LoopConfig is the [loop] section.
type LoopConfig struct {
	// Expiry is how long a new loop runs when its form doesn't say: a duration
	// such as "7d" or "36h", or "never". Omitted → DefaultLoopExpiry. The
	// server only reports it (GET /api/settings); clients fill it into the rule
	// they send, so what the form shows is what is stored.
	Expiry string `toml:"expiry"`
}

// DefaultLoopExpiry is [loop] expiry when omitted.
const DefaultLoopExpiry = "7d"

// LoopExpiryNever is the [loop] expiry value for loops that don't end by default.
const LoopExpiryNever = "never"

// LoopExpiry returns [loop] expiry: how long a new loop runs by default, or
// never = true.
func (c Config) LoopExpiry() (d time.Duration, never bool, err error) {
	raw := strings.TrimSpace(c.Loop.Expiry)
	switch raw {
	case "":
		raw = DefaultLoopExpiry
	case LoopExpiryNever:
		return 0, true, nil
	}
	d, err = util.ParseDuration(raw)
	if err == nil && d <= 0 {
		err = fmt.Errorf("must be positive")
	}
	if err != nil {
		return 0, false, fmt.Errorf("[loop] expiry = %q: %w (or %q)", c.Loop.Expiry, err, LoopExpiryNever)
	}
	return d, false, nil
}

// DefaultSkillsInitial is how many relevance-ranked skills are listed at
// session start when [skills].initial is omitted.
const DefaultSkillsInitial = 5

// SkillsInitial returns how many relevance-ranked skills to list at session
// start: [skills].initial, or DefaultSkillsInitial when omitted. A negative
// value reads as 0.
func (c Config) SkillsInitial() int {
	if c.Skills.Initial == nil {
		return DefaultSkillsInitial
	}
	return max(*c.Skills.Initial, 0)
}

// LessonsConfig is the [lessons] section: what an instance may do with the
// lessons mined from past runs.
type LessonsConfig struct {
	// Search enables the AGENT-FACING lesson corpus: recall_search over
	// lessons, recall_load of a lesson: handle, and the run-start seed.
	// Omitted (nil) → enabled. Setting it false gives a controlled run full
	// isolation from what other runs learned, while end-of-run mining, lesson
	// scoring, and the operator's /recall page keep working — this instance
	// still CONTRIBUTES lessons, it just doesn't READ them.
	//
	// A pointer so an absent key is distinguishable from an explicit false: a
	// plain bool would make every zero-valued Config silently mean "off".
	Search *bool `toml:"search"`
}

// AgentConfig is the [agent] section.
type AgentConfig struct {
	// RequireConclude makes the conclude tool the only way an autonomous agent
	// finishes. Off (the default), a reply without tool calls is an attempt to
	// conclude with its text. On, such a reply gets a note asking for conclude,
	// and the fifth in a row with no tool call between them fails the session.
	RequireConclude bool `toml:"require_conclude"`
}

// VoiceConfig is the [voice] section: Vertex AI speech-to-text dictation for
// the web UI. Opt-in: omitting [voice] (or setting enabled = false) hides the
// mic button and disables the voice endpoints.
type VoiceConfig struct {
	// Enabled explicitly turns voice dictation on or off. Omitted (nil) turns
	// voice on automatically when Project is set.
	Enabled *bool `toml:"enabled"`
	// Project is the GCP project billed for Vertex AI transcription calls.
	// When Enabled is true and Project is empty, falls back to $VERTEXAI_PROJECT.
	Project string `toml:"project"`
	// Location is the Vertex AI location ("global", "us", "eu", or a region
	// such as "us-central1"). Empty defaults to DefaultVoiceLocation.
	Location string `toml:"location"`
	// Model is the unary generateContent transcription model.
	// Empty defaults to DefaultVoiceModel.
	Model string `toml:"model"`
	// LiveModel is the streaming BidiGenerateContent transcription model.
	// Empty defaults to DefaultVoiceLiveModel; "none" disables live streaming
	// and uses unary push-to-talk only.
	LiveModel string `toml:"live_model"`
	// Mode selects transcription cleanup: "smart" (default: removes fillers and
	// resolves spoken self-corrections) or "verbatim".
	Mode string `toml:"mode"`
	// Languages is an ordered list of BCP-47 language hints (e.g.
	// ["cmn-Hans-CN", "en-US"]). Empty lets the model auto-detect.
	Languages []string `toml:"languages"`
	// Vocabulary is an optional list of up to 1000 domain terms to bias
	// recognition toward (passed as customVocabulary).
	Vocabulary []string `toml:"vocabulary"`
	// TTS configures optional Vertex AI text-to-speech playback for chat replies.
	TTS VoiceTTSConfig `toml:"tts"`
	voiceExtraConfig
}

// VoiceTTSConfig is the [voice.tts] section: Vertex AI Gemini text-to-speech
// for listening to assistant responses in the chat UI.
type VoiceTTSConfig struct {
	// Enabled turns TTS on or off. Omitted (nil) enables TTS automatically when
	// Model or Voice is set under [voice.tts].
	Enabled *bool `toml:"enabled"`
	// Location overrides [voice].location for TTS calls (default: [voice].location).
	Location string `toml:"location"`
	// Model is the Vertex AI Gemini TTS model (default: DefaultVoiceTTSModel).
	Model string `toml:"model"`
	// Voice is the prebuilt, library, or designed voice ID (default: DefaultVoiceTTSVoice).
	Voice string `toml:"voice"`
	// Style is an optional delivery instruction passed via speechMetadata.style
	// (never spoken aloud). Omitted uses DefaultVoiceTTSStyle; set to "none" for
	// an empty style.
	Style string `toml:"style"`
	// BriefModel optionally rewrites dense Markdown/tables/code into natural
	// conversational speech for "brief" playback mode. Empty defaults to
	// DefaultVoiceTTSBriefModel; "none" disables brief mode.
	BriefModel string `toml:"brief_model"`
	// BriefLocation is the Vertex location for BriefModel (default: "global").
	BriefLocation string `toml:"brief_location"`
}

// WantsEnabled reports whether [voice.tts] asks for TTS to be turned on
// (either explicitly via enabled = true, or implicitly via model/voice).
func (t VoiceTTSConfig) WantsEnabled() bool {
	if t.Enabled != nil {
		return *t.Enabled
	}
	return strings.TrimSpace(t.Model) != "" || strings.TrimSpace(t.Voice) != ""
}

// Defaults for [voice] and [voice.tts] (single source of truth in voicedefaults).
const (
	DefaultVoiceLocation      = voicedefaults.Location
	DefaultVoiceModel         = voicedefaults.Model
	DefaultVoiceLiveModel     = voicedefaults.LiveModel
	DefaultVoiceMode          = voicedefaults.Mode
	VoiceOptionNone           = "none"
	MaxVoiceVocabulary        = 1000
	DefaultVoiceTTSModel      = voicedefaults.TTSModel
	DefaultVoiceTTSVoice      = voicedefaults.TTSVoice
	DefaultVoiceTTSStyle      = voicedefaults.TTSStyle
	DefaultVoiceTTSBriefModel = voicedefaults.TTSBriefModel
	DefaultVoiceTTSBriefLoc   = voicedefaults.TTSBriefLocation
)

// VoiceTTSDefaults are the resolved [voice.tts] settings.
type VoiceTTSDefaults struct {
	Enabled       bool
	Location      string
	Model         string
	Voice         string
	Style         string
	BriefModel    string // "" when brief mode is disabled
	BriefLocation string
}

// VoiceDefaults are the resolved [voice] settings.
type VoiceDefaults struct {
	Enabled    bool
	Project    string
	Location   string
	Model      string
	LiveModel  string // "" when live streaming is disabled (live_model = "none")
	Mode       string // "smart" or "verbatim"
	Languages  []string
	Vocabulary []string
	TTS        VoiceTTSDefaults
	voiceExtraDefaults
}

// VoiceResolved validates and resolves the [voice] section.
func (c Config) VoiceResolved() (VoiceDefaults, error) {
	v := c.Voice
	if v.Enabled != nil && !*v.Enabled {
		return VoiceDefaults{}, nil
	}
	project := strings.TrimSpace(v.Project)
	if v.Enabled == nil && project == "" {
		if v.TTS.WantsEnabled() {
			return VoiceDefaults{}, fmt.Errorf("[voice.tts] is configured, but [voice] is not enabled (set [voice] project, or enabled = true with $VERTEXAI_PROJECT)")
		}
		return VoiceDefaults{}, nil
	}
	if project == "" {
		project = strings.TrimSpace(os.Getenv("VERTEXAI_PROJECT"))
	}
	if project == "" {
		return VoiceDefaults{}, fmt.Errorf("[voice] is enabled but `project` is empty and $VERTEXAI_PROJECT is unset")
	}

	location := strings.TrimSpace(v.Location)
	if location == "" {
		location = DefaultVoiceLocation
	}
	model := strings.TrimSpace(v.Model)
	if model == "" {
		model = DefaultVoiceModel
	}
	liveModel := strings.TrimSpace(v.LiveModel)
	switch {
	case liveModel == "":
		liveModel = DefaultVoiceLiveModel
	case strings.EqualFold(liveModel, VoiceOptionNone):
		liveModel = ""
	}
	mode := strings.ToLower(strings.TrimSpace(v.Mode))
	if mode == "" {
		mode = DefaultVoiceMode
	}
	if mode != "smart" && mode != "verbatim" {
		return VoiceDefaults{}, fmt.Errorf("[voice] mode = %q: want \"smart\" or \"verbatim\"", v.Mode)
	}

	langs := trimNonEmpty(v.Languages)
	vocab := trimNonEmpty(v.Vocabulary)
	if len(vocab) > MaxVoiceVocabulary {
		return VoiceDefaults{}, fmt.Errorf("[voice] vocabulary has %d entries (max %d)", len(vocab), MaxVoiceVocabulary)
	}

	var tts VoiceTTSDefaults
	t := v.TTS
	if t.WantsEnabled() {
		ttsLoc := strings.TrimSpace(t.Location)
		if ttsLoc == "" {
			ttsLoc = location
		}
		ttsModel := strings.TrimSpace(t.Model)
		if ttsModel == "" {
			ttsModel = DefaultVoiceTTSModel
		}
		ttsVoice := strings.TrimSpace(t.Voice)
		if ttsVoice == "" {
			ttsVoice = DefaultVoiceTTSVoice
		}
		ttsStyle := strings.TrimSpace(t.Style)
		switch {
		case ttsStyle == "":
			ttsStyle = DefaultVoiceTTSStyle
		case strings.EqualFold(ttsStyle, VoiceOptionNone):
			ttsStyle = ""
		}
		briefModel := strings.TrimSpace(t.BriefModel)
		switch {
		case briefModel == "":
			briefModel = DefaultVoiceTTSBriefModel
		case strings.EqualFold(briefModel, VoiceOptionNone):
			briefModel = ""
		}
		briefLoc := strings.TrimSpace(t.BriefLocation)
		if briefLoc == "" {
			briefLoc = DefaultVoiceTTSBriefLoc
		}
		tts = VoiceTTSDefaults{
			Enabled:       true,
			Location:      ttsLoc,
			Model:         ttsModel,
			Voice:         ttsVoice,
			Style:         ttsStyle,
			BriefModel:    briefModel,
			BriefLocation: briefLoc,
		}
	}

	return VoiceDefaults{
		Enabled:            true,
		Project:            project,
		Location:           location,
		Model:              model,
		LiveModel:          liveModel,
		Mode:               mode,
		Languages:          langs,
		Vocabulary:         vocab,
		TTS:                tts,
		voiceExtraDefaults: v.resolveExtras(),
	}, nil
}

func trimNonEmpty(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// ChatConfig is the [chat] section: features of the operator chat.
type ChatConfig struct {
	// A2UI lets the chatbot ask a multiple-choice question as a small A2UI
	// form (a fenced ```a2ui block) that the chat renders with the A2UI basic
	// catalog; the operator's choices come back as their reply. On by default
	// (nil); false turns it off: the chatbot's system prompt then has no note
	// about forms, and such a block renders as plain code. Sub-agents never
	// get the note: they don't talk to the operator.
	A2UI *bool `toml:"a2ui"`
}

// A2UIEnabled reports [chat] a2ui: true unless the file sets it to false.
func (c ChatConfig) A2UIEnabled() bool { return c.A2UI == nil || *c.A2UI }

// VerifyConfig is the [verify] section: the defaults a request to verify an
// agent's conclusion falls back to (see internal/verify).
type VerifyConfig struct {
	// Model runs the verifier. Empty: the verified agent's own model.
	Model string `toml:"model"`
	// MaxRounds is how many rejections end a verification (the agent then
	// concludes, marked not verified). Omitted (nil) → DefaultVerifyMaxRounds;
	// 0 = unbounded. A pointer so an absent key is distinguishable from 0.
	MaxRounds *int `toml:"max_rounds"`
}

// DefaultVerifyMaxRounds is [verify].max_rounds when omitted.
const DefaultVerifyMaxRounds = 3

// VerifyDefaults are the resolved [verify] defaults.
type VerifyDefaults struct {
	Model     string // "" = the verified agent's own model
	MaxRounds int    // 0 = unbounded
}

// VerifyDefaults resolves the [verify] section.
func (c Config) VerifyDefaults() VerifyDefaults {
	d := VerifyDefaults{Model: c.Verify.Model, MaxRounds: DefaultVerifyMaxRounds}
	if c.Verify.MaxRounds != nil {
		d.MaxRounds = *c.Verify.MaxRounds
	}
	return d
}

// DefaultSkillsDir is the fallback when [skills].dirs is omitted from
// config.toml. Empty by default; a 1P init in load_internal.go overrides it
// to the canonical 1P skill tree. Set [skills].dirs explicitly to point at
// your own directory of SKILL.md files.
var DefaultSkillsDir = ""

// EmbedModelLocal and EmbedModelNone are the embed_model values that name no
// API model: the built-in local embedder (BM25 only in a binary built without
// its table), and recall switched off.
const (
	EmbedModelLocal = "local"
	EmbedModelNone  = "none"
)

// DefaultEmbedModel is the embedding model used for recall when embed_model is
// unset: the built-in local embedder in OSS, so recall works with no API; a 1P
// init in load_internal.go overrides it.
var DefaultEmbedModel = EmbedModelLocal

// DefaultListen is the serve bind address when [listen] is unset. localhost in
// OSS (safe default — not exposed to the network).
var DefaultListen = "localhost:26759"

// DefaultAmplioBinPath is the fallback for amplio_bin_paths in config.toml
// (appended to $PATH at startup). Empty in OSS; a 1P init in
// load_internal.go overrides it to the corp release dir holding amplio's
// shipped 1P CLI tools.
var DefaultAmplioBinPath = ""

// BinPaths returns the directories to append to $PATH at startup, falling back
// to the built-in default only when amplio_bin_paths is omitted entirely (nil).
// An explicit empty list disables the append.
func (c Config) BinPaths() []string {
	if c.AmplioBinPaths == nil {
		return []string{DefaultAmplioBinPath}
	}
	return c.AmplioBinPaths
}

// SkillDirs returns the configured skill source directories, falling back to the
// built-in default only when [skills].dirs is omitted entirely (nil). An
// explicit empty list disables skills.
func (c Config) SkillDirs() []string {
	if c.Skills.Dirs == nil {
		return []string{DefaultSkillsDir}
	}
	return c.Skills.Dirs
}

// LessonSearchEnabled reports whether agents may search the lesson corpus.
// Default (key absent) is enabled.
func (c Config) LessonSearchEnabled() bool {
	return c.Lessons.Search == nil || *c.Lessons.Search
}

// EmbedModelOrDefault returns the configured embedding model, or the built-in
// default when unset. Callers treat "" like EmbedModelNone (no recall).
func (c Config) EmbedModelOrDefault() string {
	if c.EmbedModel != "" {
		return c.EmbedModel
	}
	return DefaultEmbedModel
}

// DefaultAgentType and DefaultWorkspace are the GLOBAL fallbacks for a run's
// agent type and working directory.
const (
	DefaultAgentType = "standard_agent"
	DefaultWorkspace = "."
)

// RunDefaults is the [run] section. Currently it carries only the agent model menu.
type RunDefaults struct {
	LLMs []string `toml:"llms"` // agent model menu; the first is the default
}

// DefaultLLM is the default agent model (the first configured), or "" if none.
func (c Config) DefaultLLM() string {
	if len(c.Run.LLMs) > 0 {
		return c.Run.LLMs[0]
	}
	return ""
}

// DefaultConfig is the authoritative fallback. A user's config.toml overrides
// these per-key; anything it omits keeps these values.
func DefaultConfig() Config {
	return Config{
		Listen: DefaultListen,
	}
}

// ConfigPath is the config file location for a data directory.
func ConfigPath(dataDir string) string {
	return filepath.Join(dataDir, "config.toml")
}

// Load reads <dataDir>/config.toml over DefaultConfig. A missing file is fine
// (pure defaults). DB defaults to <dataDir>/amplio.db when unset.
func Load(dataDir string) (Config, error) {
	cfg := DefaultConfig()
	path := ConfigPath(dataDir)
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		// Defaults only — legitimate when everything comes from flags or the
		// environment, but say so: a missing file and a missing KEY otherwise
		// produce the same "missing required config" error, and the usual cause
		// is a data dir that isn't the one being edited (an unexpanded ~ in
		// --data-dir makes a literal "~" directory).
		slog.Warn("no config file; using defaults", "path", path)
	case err != nil:
		return Config{}, fmt.Errorf("read config %s: %w", path, err)
	default:
		if err := toml.Unmarshal(data, &cfg); err != nil {
			return Config{}, fmt.Errorf("parse config %s: %w", path, err)
		}
	}
	cfg.DB = expandTilde(cfg.DB)
	for i, d := range cfg.Skills.Dirs {
		cfg.Skills.Dirs[i] = expandTilde(d)
	}
	for i, d := range cfg.Skills.Pinned {
		cfg.Skills.Pinned[i] = expandTilde(d)
	}
	if cfg.DB == "" {
		cfg.DB = filepath.Join(dataDir, "amplio.db")
	}
	return cfg, nil
}

// Overrides carries the command-line flag values for the layered knobs, so
// Resolve can apply the FLAG > ENV > CONFIG > DEFAULT precedence uniformly.
// Each field is the raw flag value (""/nil = flag not given). SkillDirsSet
// distinguishes "--skill-dir not passed" from "--skill-dir explicitly cleared",
// since an empty skill-dir list is meaningful (disables skills).
type Overrides struct {
	SystemLLMHQ   string
	SystemLLMFast string
	EmbedModel    string
	SkillDirs     []string
	SkillDirsSet  bool
	LessonSearch  *bool // nil = --lesson-search not passed
}

// Resolve loads <dataDir>/config.toml and overlays the flag/env layers on top,
// yielding the effective Config. Precedence per knob: flag > env > config-file >
// built-in default. The required system tiers (hq + fast) must resolve to a
// non-empty value or Resolve returns an error naming the flag/env to set.
//
// This is the single resolution point for serve / headless run / headless
// resume, replacing the per-command inline checks.
func Resolve(dataDir string, o Overrides) (Config, error) {
	cfg, err := Load(dataDir)
	if err != nil {
		return Config{}, err
	}

	// Scalars: flag > env > (already-loaded config/default).
	cfg.SystemLLMHQ = firstNonEmpty(o.SystemLLMHQ, os.Getenv(EnvSystemLLMHQ), cfg.SystemLLMHQ)
	cfg.SystemLLMFast = firstNonEmpty(o.SystemLLMFast, os.Getenv(EnvSystemLLMFast), cfg.SystemLLMFast)
	cfg.EmbedModel = firstNonEmpty(o.EmbedModel, os.Getenv(EnvEmbedModel), cfg.EmbedModel)

	// Lesson search (tri-state bool): an explicit flag wins, then the env var,
	// then the config key, then the default (enabled). An unparseable env value
	// is an ERROR rather than a fallback — this switch exists to guarantee an
	// isolated run, and silently re-enabling recall because of a typo would
	// contaminate exactly the experiment it was set for.
	if o.LessonSearch != nil {
		cfg.Lessons.Search = o.LessonSearch
	} else if raw := strings.TrimSpace(os.Getenv(EnvLessonSearch)); raw != "" {
		// Empty reads as unset, like every other env layer here: an exported-but-
		// empty variable is a shell artefact, not an instruction.
		v, err := strconv.ParseBool(raw)
		if err != nil {
			return Config{}, fmt.Errorf("%s=%q: want a boolean (1/0, true/false)", EnvLessonSearch, raw)
		}
		cfg.Lessons.Search = &v
	}

	// Skill dirs (list, REPLACE semantics): the highest layer that is SET wins
	// wholesale. flag-set (SkillDirsSet) > env-set (LookupEnv) > config (handled
	// by SkillDirs()/the [skills].dirs nil-vs-empty distinction).
	if o.SkillDirsSet {
		cfg.Skills.Dirs = o.SkillDirs
	} else if env, ok := os.LookupEnv(EnvSkillDirs); ok {
		cfg.Skills.Dirs = filepath.SplitList(env)
	}
	for i, d := range cfg.Skills.Dirs {
		cfg.Skills.Dirs[i] = expandTilde(d) // also covers the flag and env forms
	}

	// Required: the system tiers drive the process-global observer/finalizer and
	// reactive compaction; without them the run-hosting modes can't function.
	if cfg.SystemLLMHQ == "" {
		return Config{}, requiredErr("--system-llm-hq", EnvSystemLLMHQ, "system_llm_hq")
	}
	if cfg.SystemLLMFast == "" {
		return Config{}, requiredErr("--system-llm-fast", EnvSystemLLMFast, "system_llm_fast")
	}
	if r := cfg.Verify.MaxRounds; r != nil && *r < 0 {
		return Config{}, fmt.Errorf("[verify] max_rounds = %d: want 0 (unbounded) or more", *r)
	}
	if _, _, err := cfg.LoopExpiry(); err != nil {
		return Config{}, err
	}
	if _, err := cfg.VoiceResolved(); err != nil {
		return Config{}, err
	}
	// Fail fast rather than falling back to a system tier: the rewrite is shown
	// to the operator as the agent's own words restated, so which model produced
	// it is a choice, not a default.
	if len(cfg.ResponseRewrite.For) > 0 && cfg.ResponseRewrite.Model == "" {
		return Config{}, fmt.Errorf(
			"[response_rewrite] lists %d model(s) in `for` but sets no `model`: "+
				"name the spec that should do the rewriting, or remove `for` to disable it",
			len(cfg.ResponseRewrite.For))
	}
	return cfg, nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func requiredErr(flagName, envVar, tomlKey string) error {
	return fmt.Errorf(
		"missing required config %s: pass %s=<provider:model>, set $%s, or add %s to %s",
		tomlKey, flagName, envVar, tomlKey, ConfigPath(DataDir()),
	)
}
