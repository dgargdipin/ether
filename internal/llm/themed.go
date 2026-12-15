package llm

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/egress"
)

// Size for up to 42 title tuples, with extra room for models whose limit
// includes both reasoning and the visible answer.
func themedRowsBudget(provider config.LLMProvider, model string) (tokens int, effort string) {
	model = strings.ToLower(model)
	if i := strings.LastIndexByte(model, '/'); i >= 0 {
		model = model[i+1:]
	}
	switch {
	case provider.API == config.LLMAPIAnthropic:
		if strings.HasPrefix(model, "claude-fable") || strings.HasPrefix(model, "claude-mythos") ||
			strings.HasPrefix(model, "claude-opus-5") || strings.HasPrefix(model, "claude-sonnet-5") ||
			strings.HasPrefix(model, "claude-haiku-5") || strings.HasPrefix(model, "claude-opus-4-5") ||
			strings.HasPrefix(model, "claude-opus-4-6") || strings.HasPrefix(model, "claude-opus-4-7") ||
			strings.HasPrefix(model, "claude-opus-4-8") ||
			strings.HasPrefix(model, "claude-sonnet-4-6") {
			return 8192, "low"
		}
	case provider.API == config.LLMAPIGoogle:
		if strings.HasPrefix(model, "gemini-2.5") || strings.HasPrefix(model, "gemini-3") || strings.HasPrefix(model, "gemini-4") {
			return 6144, "low"
		}
	case provider.ID == "openrouter":
		// OpenRouter translates its reasoning option for the routed model.
		return 8192, "low"
	case strings.HasPrefix(model, "gpt-5"), strings.HasPrefix(model, "gpt-6"),
		strings.HasPrefix(model, "o3"), strings.HasPrefix(model, "o4"):
		return 8192, "low"
	case strings.HasPrefix(model, "o1"):
		// Some older o-series models don't accept reasoning effort.
		return 8192, ""
	case provider.ID == "ollama" && strings.HasPrefix(model, "qwen3") && !strings.Contains(model, "thinking"):
		return 4096, "none"
	case strings.Contains(model, "gpt-oss"), strings.Contains(model, "deepseek-r1"), strings.Contains(model, "deepseek-v4"),
		strings.Contains(model, "qwen3"), strings.Contains(model, "thinking"),
		strings.HasPrefix(model, "grok-3-mini"), provider.ID == "deepseek":
		return 8192, "low"
	}
	// Routers and local servers may hide the model family behind an alias.
	// Keep the compatible baseline and grow it only after a cut-off.
	return defaultChatMaxTokens, ""
}

func (c *Client) requestThemedRows(ctx context.Context, cfg config.LLM, msgs []Message, budget int, effort string, jsonMode bool) (string, error) {
	p, base := cfg.Endpoint()
	if !cfg.Enabled || base == "" || cfg.Model == "" {
		return "", ErrNotConfigured
	}
	if cfg.BuiltIn {
		ctx = egress.WithOperatorCredential(ctx)
	}
	if p.API == config.LLMAPIAnthropic {
		content, err := c.anthropicComplete(ctx, base, cfg, msgs, budget, effort)
		if effort != "" && rejectsThemedOptions(err) && ctx.Err() == nil {
			content, err = c.anthropicChatBudget(ctx, base, cfg, msgs, budget)
		}
		return StripReasoning(content), err
	}
	if p.API == config.LLMAPIGoogle {
		base += "/openai"
	}
	content, err := c.openAIComplete(ctx, base, cfg, msgs, jsonMode, budget, nil, effort)
	return StripReasoning(content), err
}

func rejectsThemedOptions(err error) bool {
	var providerErr *providerHTTPError
	return errors.As(err, &providerErr) &&
		(providerErr.code == http.StatusBadRequest || providerErr.code == http.StatusUnprocessableEntity)
}

type themedRowsTruncated struct {
	provider, model string
	budget          int
}

func (e *themedRowsTruncated) Error() string {
	return "the model ran out of room before returning usable themed recommendations"
}

func (e *themedRowsTruncated) Unwrap() error { return errTruncated }
