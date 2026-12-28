package app

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strings"
	"time"
)

const defaultRankTokens = 256

func (c monitorConfig) outputLimit() int {
	if c.maxOutput == 0 {
		return defaultRankTokens
	}
	return c.maxOutput
}

func validRankKey(key string) bool {
	return key != "" && !strings.ContainsAny(key, " \t\r\n")
}

// --ai alone preserves the existing Ollama Cloud opt-in. Never switch
// providers on error or select a provider by inspecting the environment.
const ollamaPinnedModel = "deepseek-v4.1-flash:1214"

func (c monitorConfig) validRankConfig() bool {
	return validRankLimits(c.budget, c.outputLimit()) && (c.outputLimit() <= 1024 || c.usesThinking())
}

func (c monitorConfig) usesThinking() bool {
	return c.aiProvider == ollamaCloud.command && (c.thinking == "max" || c.thinking == "high" || c.thinking == "low")
}

func (c monitorConfig) rankProvider() (cloudProvider, bool) {
	name := c.aiProvider
	switch name {
	case ollamaCloud.command:
		p := ollamaCloud
		p.model = ollamaPinnedModel
		return p, true
	case "":
		return ollamaCloud, true
	case deepSeek.command:
		return deepSeek, true
	case openAIRank.command:
		return openAIRank, true
	default:
		return cloudProvider{}, false
	}
}

func (m *monitor) rank(ctx context.Context, e *incident) {
	if !m.cfg.ai {
		return
	}
	e.AI, e.Alternative, e.Usage = nil, nil, nil
	e.AIStatus, e.AIReason, e.AIValidation = "skipped", "", ""
	data, err := e.modelEvidence()
	if err != nil {
		e.AIReason = "evidence"
		return
	}
	choice, ok := m.rankInput(ctx, e, data)
	if !ok {
		return
	}
	for i, c := range data.Candidates {
		switch c.ID {
		case choice.Primary:
			e.AI = &e.Findings[i]
		case choice.Alternative:
			e.Alternative = &e.Findings[i]
		}
	}
}

// Both monitor paths share admission, deadlines, accounting and validation.
// Callers map the validated references to local checks, never generated prose.
func (m *monitor) rankInput(ctx context.Context, e *incident, data rcaInput) (rcaChoice, bool) {
	e.AIValidation = ""
	provider, ok := m.cfg.rankProvider()
	limit := m.cfg.outputLimit()
	if !m.cfg.ai || !ok || !m.cfg.validRankConfig() {
		e.AIReason, e.AIValidation = "invalid", "config"
		return rcaChoice{}, false
	}
	e.AIProvider, e.AIModel = provider.command, provider.model
	body, err := rankBody(provider, data, limit, m.cfg.thinking)
	if err != nil {
		e.AIReason, e.AIValidation = "invalid", "request"
		return rcaChoice{}, false
	}
	key := os.Getenv(provider.keyEnv)
	if !validRankKey(key) {
		e.AIStatus, e.AIReason = "fallback", "auth"
		return rcaChoice{}, false
	}
	if reason := m.budget.reserve(ctx, e.ID, m.cfg.budget, limit); reason != "" {
		e.AIReason = reason
		if reason == "budget" {
			e.AIStatus = "budget"
		}
		return rcaChoice{}, false
	}
	rt := m.transport
	if rt == nil {
		tr := &http.Transport{DisableKeepAlives: true, MaxResponseHeaderBytes: 64 << 10}
		defer tr.CloseIdleConnections()
		rt = tr
	}
	var run cloudRun
	defer func() { m.budget.finish(run.Usage) }()
	timeout := cloudTimeout
	if m.cfg.usesThinking() {
		timeout = 60 * time.Second
	}
	raw, err := postCloudWithTimeout(ctx, provider, key, body, rt, &run, timeout)
	e.AIStatus = "fallback"
	if err != nil || ctx.Err() != nil {
		switch {
		case errors.Is(ctx.Err(), context.Canceled):
			e.AIReason = "cancelled"
		case errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded):
			e.AIReason = "timeout"
		default:
			e.AIReason = cloudFailure(run.Status)
		}
		return rcaChoice{}, false
	}
	answer, reason := rankAnswer(provider, raw, &run)
	e.Usage = run.Usage
	if reason == "" && run.Usage != nil && run.Usage.Completion > limit {
		reason = "output_limit"
	}
	var choice rcaChoice
	if reason == "" {
		choice, reason = data.parseChoiceReason(answer)
	}
	if reason != "" {
		e.AIReason, e.AIValidation = "invalid", reason
		return rcaChoice{}, false
	}
	e.AIStatus = "selected"
	return choice, true
}
