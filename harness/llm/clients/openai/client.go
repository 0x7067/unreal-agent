package openai

import (
	"encoding/json/jsontext"
	"errors"
	"strings"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/llm/responsesapi"
	"github.com/unreallabsai/unreal-agent/harness/primitives"
)

const BaseURL = "https://api.openai.com/v1"

type Config struct {
	APIKey      string
	BaseURL     string
	MaxAttempts *int
	Trace       func(Exchange)
}

type Exchange = responsesapi.Exchange

type Client struct {
	llm.Adapter
	remote *primitives.RemoteClient
}

var _ llm.Adapter = (*Client)(nil)

func NewClient(config Config) (*Client, error) {
	if config.APIKey == "" {
		return nil, errors.New("OpenAI API key must be set")
	}
	baseURL := strings.TrimRight(strings.TrimSpace(config.BaseURL), "/")
	if baseURL == "" {
		return nil, errors.New("OpenAI base URL must be set")
	}

	remote := primitives.NewRemoteClient()
	var modelExtensions func(string) map[string]jsontext.Value
	if baseURL == BaseURL {
		modelExtensions = promptCacheOptions
	}
	adapter, err := responsesapi.NewAdapter(remote, responsesapi.Config{
		Endpoint: baseURL + "/responses",
		Headers: map[string][]string{
			"Authorization": {"Bearer " + config.APIKey},
			"Content-Type":  {"application/json"},
		},
		Trace:             config.Trace,
		MaxAttempts:       config.MaxAttempts,
		CacheKeyPlacement: responsesapi.CacheKeyPlacement{UsePromptCacheKeyField: true},
		ModelExtensions:   modelExtensions,
	})
	if err != nil {
		_ = remote.Close()
		return nil, err
	}
	return &Client{Adapter: adapter, remote: remote}, nil
}

func promptCacheOptions(model string) map[string]jsontext.Value {
	if model != "gpt-5.6" && !strings.HasPrefix(model, "gpt-5.6-") && !strings.HasPrefix(model, "gpt-6-") && !strings.HasPrefix(model, "gpt-6.") {
		return nil
	}
	return map[string]jsontext.Value{"prompt_cache_options": jsontext.Value(`{"mode":"implicit","ttl":"30m"}`)}
}

func (client *Client) Close() error {
	return client.remote.Close()
}
