package brain

import (
	"context"

	"github.com/Icewater1337/fridolin/internal/chat"
	"github.com/Icewater1337/fridolin/internal/history"
	"github.com/Icewater1337/fridolin/internal/manifest"
	"github.com/Icewater1337/fridolin/internal/prompt"
)

// brainQueueInterrupt is the runtime protocol value. Composition pins it to
// the independently owned configuration enum without a runtime config import.
const QueueInterrupt = "interrupt"

// brainInputRules supplies content-only decisions from command composition.
// The runtime does not depend on transport identity or pipeline filtering.
type InputRules struct {
	Chats     func(chat.Inbound) []string
	Observe   func(string, chat.Inbound) bool
	BuildChat func(string) bool
	// Recall returns what the brain's memory index recalls for m, to go
	// into its run's prompt, given its manifest and the history the
	// prompt shows already; nil for nothing.
	Recall func(r RecallRequest) []prompt.Recalled
	// Hydrate brings the files of a run's message back from the vault's
	// cold tier before the run's prompt is built; nil without a vault.
	Hydrate func(ctx context.Context, brainID string, paths []string)
	// FullAccessNodes names the nodes that grant brainID full access now
	// (trusted brain, node offers and the owner approved); nil for none.
	FullAccessNodes func(brainID string) []string
}

// RecallRequest is what Recall is asked for one run.
type RecallRequest struct {
	ID, Dir  string
	Manifest manifest.Manifest
	Message  chat.Inbound
	// Shown is the history the prompt shows: the chat's recent messages
	// and what went out since.
	Shown []history.Entry
}

// brainGlobals is the runtime-owned snapshot projected by the command. Its
// defaults contain no per-brain manifest or prompt selection. The Codex and
// Antigravity values remain distinct because those providers ignore Claude
// overrides.
type Globals struct {
	Defaults                            Settings
	CodexModel, CodexEffort             string
	AntigravityModel, AntigravityEffort string
	RunLimit                            int
}

// mergeBrainSettings applies only the manifest's run overrides. It reads no
// process state and owns every mutable settings slice, as settingsFor did.
func MergeSettings(g Globals, sp manifest.Spec) *Settings {
	m := sp.Manifest
	s := g.Defaults
	s.Name, s.Manifest, s.PromptFile, s.Observe = m.Name, m, sp.PromptFile, m.Observe
	if m.Model != "" {
		s.Model = m.Model
	}
	if m.Effort != "" {
		s.Effort = m.Effort
	}
	tools := g.Defaults.DisallowedTools
	if m.DisallowedTools != nil {
		tools = *m.DisallowedTools
	}
	s.DisallowedTools = append([]string(nil), tools...)
	s.OTPMarkers = append([]string(nil), g.Defaults.OTPMarkers...)
	s.EnvPassthrough = append([]string(nil), g.Defaults.EnvPassthrough...)
	// A brain's own provider wins over agent_provider; a brain.json's
	// model and effort are Claude's.
	s.Provider = manifest.ProviderOf(g.Defaults.Provider, m)
	switch s.Provider {
	case manifest.ProviderCodex:
		s.Model, s.Effort = g.CodexModel, g.CodexEffort
	case manifest.ProviderAntigravity:
		s.Model, s.Effort = g.AntigravityModel, g.AntigravityEffort
	case manifest.ProviderClaude:
	}
	return &s
}
