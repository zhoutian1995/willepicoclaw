//go:build embed

package providers

import (
	"fmt"
	"strings"

	"github.com/sipeed/picoclaw/pkg/config"
)

// CreateProvider creates an LLM provider (embed build: HTTPProvider only, no native SDKs)
func CreateProvider(cfg *config.Config) (LLMProvider, error) {
	model := cfg.Agents.Defaults.Model
	providerName := strings.ToLower(cfg.Agents.Defaults.Provider)

	var apiKey, apiBase, proxy string

	if providerName != "" {
		switch providerName {
		case "fucheers":
			if cfg.Providers.Fucheers.APIKey != "" {
				apiKey = cfg.Providers.Fucheers.APIKey
				apiBase = cfg.Providers.Fucheers.APIBase
				proxy = cfg.Providers.Fucheers.Proxy
				if apiBase == "" {
					apiBase = "https://www.fucheers.top/v1"
				}
			}
		case "hajimi":
			if cfg.Providers.Hajimi.APIKey != "" {
				apiKey = cfg.Providers.Hajimi.APIKey
				apiBase = cfg.Providers.Hajimi.APIBase
				proxy = cfg.Providers.Hajimi.Proxy
				if apiBase == "" {
					apiBase = "https://free.aipro.love/v1"
				}
			}
		case "anthropic", "claude":
			apiKey = cfg.Providers.Anthropic.APIKey
			apiBase = cfg.Providers.Anthropic.APIBase
			proxy = cfg.Providers.Anthropic.Proxy
			if apiBase == "" {
				apiBase = "https://api.anthropic.com/v1"
			}
		case "openai", "gpt":
			apiKey = cfg.Providers.OpenAI.APIKey
			apiBase = cfg.Providers.OpenAI.APIBase
			proxy = cfg.Providers.OpenAI.Proxy
			if apiBase == "" {
				apiBase = "https://api.openai.com/v1"
			}
		case "openrouter":
			apiKey = cfg.Providers.OpenRouter.APIKey
			proxy = cfg.Providers.OpenRouter.Proxy
			if cfg.Providers.OpenRouter.APIBase != "" {
				apiBase = cfg.Providers.OpenRouter.APIBase
			} else {
				apiBase = "https://openrouter.ai/api/v1"
			}
		case "groq":
			apiKey = cfg.Providers.Groq.APIKey
			apiBase = cfg.Providers.Groq.APIBase
			if apiBase == "" {
				apiBase = "https://api.groq.com/openai/v1"
			}
		case "bailian":
			if cfg.Providers.Bailian.APIKey != "" {
				apiKey = cfg.Providers.Bailian.APIKey
				apiBase = cfg.Providers.Bailian.APIBase
				proxy = cfg.Providers.Bailian.Proxy
				if apiBase == "" {
					apiBase = "https://coding.dashscope.aliyuncs.com/v1"
				}
			}
		default:
			return nil, fmt.Errorf("unsupported provider in embed build: %s (only HTTPProvider-based providers available)", providerName)
		}
	}

	if apiKey == "" {
		return nil, fmt.Errorf("no API key configured for provider %q (model: %s)", providerName, model)
	}
	if apiBase == "" {
		return nil, fmt.Errorf("no API base configured for provider %q (model: %s)", providerName, model)
	}

	return NewHTTPProvider(apiKey, apiBase, proxy), nil
}
