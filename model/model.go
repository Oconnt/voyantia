// Package model selects the inference backend used by Voyantia's ADK agents.
package model

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"

	adkmodel "google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/model/anthropicmodel"
	"google.golang.org/adk/v2/model/gemini"
	"google.golang.org/adk/v2/model/openaimodel"
	"google.golang.org/genai"
)

// M4 counts thinking and final text against the same completion limit. Use a
// bounded effort for workflow nodes, which share a deadline across the DAG.
type miniMaxM4Chat struct{ adkmodel.LLM }

func (miniMaxM4Chat) WorkflowThinkingLevel() genai.ThinkingLevel { return genai.ThinkingLevelLow }

type Config struct {
	Provider string
	Name     string
	APIKey   string `json:"-"`
	BaseURL  string
}

type endpoint struct{ key, base string }

var endpoints = map[string]endpoint{
	"gemini":            {"GOOGLE_API_KEY", ""},
	"openai":            {"OPENAI_API_KEY", "https://api.openai.com/v1"},
	"claude":            {"ANTHROPIC_API_KEY", "https://api.anthropic.com"},
	"grok":              {"XAI_API_KEY", "https://api.x.ai/v1"},
	"deepseek":          {"DEEPSEEK_API_KEY", "https://api.deepseek.com/v1"},
	"kimi":              {"MOONSHOT_API_KEY", "https://api.moonshot.cn/v1"},
	"minimax":           {"MINIMAX_API_KEY", "https://api.minimaxi.com/v1"},
	"qwen":              {"DASHSCOPE_API_KEY", "https://dashscope.aliyuncs.com/compatible-mode/v1"},
	"openai-compatible": {"AIOPS_MODEL_API_KEY", ""},
}

var ErrMissingAPIKey = errors.New("missing model API key")

func FromEnv() (Config, error) {
	provider := strings.ToLower(strings.TrimSpace(os.Getenv("AIOPS_MODEL_PROVIDER")))
	switch provider {
	case "":
		provider = "gemini"
	case "gpt":
		provider = "openai"
	case "anthropic":
		provider = "claude"
	case "xai":
		provider = "grok"
	}
	ep, ok := endpoints[provider]
	if !ok {
		return Config{}, fmt.Errorf("unsupported AIOPS_MODEL_PROVIDER %q", provider)
	}
	cfg := Config{Provider: provider, Name: strings.TrimSpace(os.Getenv("AIOPS_MODEL_NAME")), BaseURL: strings.TrimSpace(os.Getenv("AIOPS_MODEL_BASE_URL")), APIKey: strings.TrimSpace(os.Getenv("AIOPS_MODEL_API_KEY"))}
	if cfg.Name == "" && provider == "gemini" {
		cfg.Name = strings.TrimSpace(os.Getenv("GEMINI_MODEL"))
		if cfg.Name == "" {
			cfg.Name = "gemini-flash-latest"
		}
	}
	if cfg.APIKey == "" {
		cfg.APIKey = strings.TrimSpace(os.Getenv(ep.key))
	}
	if cfg.APIKey == "" {
		return cfg, fmt.Errorf("%w: set %s or AIOPS_MODEL_API_KEY for %s", ErrMissingAPIKey, ep.key, provider)
	}
	return cfg, cfg.validate()
}

func (c Config) validate() error {
	if _, ok := endpoints[c.Provider]; !ok {
		return fmt.Errorf("unknown model provider %q", c.Provider)
	}
	if c.Name == "" || c.APIKey == "" {
		return fmt.Errorf("provider %s requires AIOPS_MODEL_NAME and an API key", c.Provider)
	}
	if c.BaseURL == "" {
		if c.Provider == "openai-compatible" {
			return fmt.Errorf("set AIOPS_MODEL_BASE_URL for openai-compatible")
		}
		return nil
	}
	u, err := url.Parse(c.BaseURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("invalid AIOPS_MODEL_BASE_URL")
	}
	return nil
}

func New(ctx context.Context, c Config) (adkmodel.LLM, error) {
	return newModel(ctx, c, http.DefaultTransport)
}

func newModel(ctx context.Context, c Config, transport http.RoundTripper) (adkmodel.LLM, error) {
	if err := c.validate(); err != nil {
		return nil, err
	}
	base := c.BaseURL
	if base == "" {
		base = endpoints[c.Provider].base
	}
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	// MiniMax exposes both Messages and Chat Completions under distinct bases.
	if c.Provider == "minimax" {
		u, err := url.Parse(base)
		if err != nil {
			return nil, err
		}
		if strings.HasSuffix(strings.TrimRight(u.Path, "/"), "/anthropic") {
			return anthropicmodel.NewModel(ctx, c.Name, anthropicmodel.ClientConfig{
				AuthToken: c.APIKey, BaseURL: base, HTTPClient: client,
			})
		}
	}
	switch c.Provider {
	case "gemini":
		return gemini.NewModel(ctx, c.Name, &genai.ClientConfig{APIKey: c.APIKey, HTTPClient: client, Backend: genai.BackendGeminiAPI, HTTPOptions: genai.HTTPOptions{BaseURL: base}})
	case "claude":
		return anthropicmodel.NewModel(ctx, c.Name, anthropicmodel.ClientConfig{APIKey: c.APIKey, BaseURL: base, HTTPClient: client})
	case "openai", "grok":
		return openaimodel.NewModel(ctx, c.Name, &openaimodel.ClientConfig{APIKey: c.APIKey, BaseURL: base, API: openaimodel.APIResponses, HTTPClient: client})
	default:
		m4 := c.Provider == "minimax" && strings.EqualFold(c.Name, "MiniMax-M4")
		client.Transport = chatTransport{provider: c.Provider, miniMaxM4: m4, next: transport}
		llm, err := openaimodel.NewModel(ctx, c.Name, &openaimodel.ClientConfig{APIKey: c.APIKey, BaseURL: base, API: openaimodel.APIChatCompletions, HTTPClient: client})
		if err != nil || !m4 {
			return llm, err
		}
		return miniMaxM4Chat{llm}, nil
	}
}

// NewRestricted applies the controller's HTTPS destination policy to every inference request.
func NewRestricted(ctx context.Context, c Config, authorities []string) (adkmodel.LLM, error) {
	return newModel(ctx, c, restrictedTransport{authorities})
}

type restrictedTransport struct{ authorities []string }

func (t restrictedTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Scheme == "https" && r.URL.User == nil {
		for _, host := range t.authorities {
			if strings.EqualFold(r.URL.Host, host) {
				return http.DefaultTransport.RoundTrip(r)
			}
		}
	}
	return nil, errors.New("model destination outside AX policy")
}
