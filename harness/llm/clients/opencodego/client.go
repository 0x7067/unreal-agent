// Package opencodego provides a client for the OpenCode Go Responses API.
package opencodego

import (
	"context"
	"errors"
	"strings"
	"uuid"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/llm/responsesapi"
	"github.com/unreallabsai/unreal-agent/harness/primitives"
)

const BaseURL = "https://opencode.ai/inference/go/openai/v1"

type Config struct {
	APIKey      string
	BaseURL     string
	MaxAttempts *int
}

type Client struct {
	adapter llm.Adapter
	remote  *primitives.RemoteClient
}

func NewClient(config Config) (*Client, error) {
	if config.APIKey == "" {
		return nil, errors.New("OpenCode Go API key must be set")
	}
	baseURL := strings.TrimRight(strings.TrimSpace(config.BaseURL), "/")
	if baseURL == "" {
		baseURL = BaseURL
	}

	remote := primitives.NewRemoteClient()
	adapter, err := responsesapi.NewAdapter(remote, responsesapi.Config{
		Endpoint: baseURL + "/responses",
		Headers: map[string][]string{
			"Authorization": {"Bearer " + config.APIKey},
			"Content-Type":  {"application/json"},
			"User-Agent":    {"unreal-agent"},
		},
		CacheKeyPlacement: responsesapi.CacheKeyPlacement{Header: "x-opencode-session", UsePromptCacheKeyField: true},
		MaxAttempts:       config.MaxAttempts,
	})
	if err != nil {
		return nil, errors.Join(err, remote.Close())
	}
	return &Client{adapter: adapter, remote: remote}, nil
}

func (client *Client) Respond(ctx context.Context, request llm.Request, options llm.RequestOptions) (llm.Response, error) {
	// Requests without a conversation key still need a session for routing.
	if options.CacheKey == "" {
		options.CacheKey = uuid.New().String()
	}
	return client.adapter.Respond(ctx, request, options)
}

func (client *Client) Close() error {
	return client.remote.Close()
}
