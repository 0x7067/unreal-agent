package openrouter

import (
	"encoding/json/jsontext"
	"errors"
	"net/http"
	"strings"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/llm/responsesapi"
	"github.com/unreallabsai/unreal-agent/harness/primitives"
)

type Config struct {
	APIKey      string
	BaseURL     string
	MaxAttempts *int
	Trace       func(Exchange)
	HTTPClient  *http.Client
}

type Exchange = responsesapi.Exchange

type Client struct {
	llm.Adapter
	remote *primitives.RemoteClient
}

var _ llm.Adapter = (*Client)(nil)

func NewClient(config Config) (*Client, error) {
	if config.APIKey == "" {
		return nil, errors.New("OpenRouter API key must be set")
	}
	baseURL := strings.TrimRight(strings.TrimSpace(config.BaseURL), "/")
	if baseURL == "" {
		return nil, errors.New("OpenRouter base URL must be set")
	}

	var remote *primitives.RemoteClient
	if config.HTTPClient != nil {
		remote = primitives.NewRemoteClientWithHTTPClient(config.HTTPClient)
	} else {
		remote = primitives.NewRemoteClient()
	}
	adapter, err := responsesapi.NewAdapter(remote, responsesapi.Config{
		Endpoint: baseURL + "/responses",
		Headers: map[string][]string{
			"Authorization": {"Bearer " + config.APIKey},
			"Content-Type":  {"application/json"},
		},
		Trace:             config.Trace,
		MaxAttempts:       config.MaxAttempts,
		CacheKeyPlacement: responsesapi.CacheKeyPlacement{Header: "x-session-id"},
		// Responses supports top-level cache breakpoints for Claude.
		ModelExtensions: func(model string) map[string]jsontext.Value {
			if strings.HasPrefix(model, "anthropic/claude-") {
				return map[string]jsontext.Value{"cache_control": jsontext.Value(`{"type":"ephemeral","ttl":"1h"}`)}
			}
			return nil
		},
	})
	if err != nil {
		_ = remote.Close()
		return nil, err
	}
	return &Client{Adapter: adapter, remote: remote}, nil
}

func (client *Client) Close() error {
	return client.remote.Close()
}
