// Package homellama connects the harness to the local llama-swap gateway.
package homellama

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"
	"uuid"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/primitives"
)

const (
	BaseURL      = "http://100.64.0.2/v1"
	DefaultModel = "qwen3.8-pi-cuda"
)

type Client struct {
	endpoint    string
	apiKey      string
	maxAttempts int
	remote      *primitives.RemoteClient
}

func NewClient(apiKey, baseURL string, maxAttempts int) (*Client, error) {
	if apiKey == "" {
		return nil, errors.New("home-llama API key must be set")
	}
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		baseURL = BaseURL
	}
	if maxAttempts <= 0 {
		return nil, errors.New("max attempts must be positive")
	}
	return &Client{endpoint: baseURL + "/chat/completions", apiKey: apiKey,
		maxAttempts: maxAttempts, remote: primitives.NewRemoteClient()}, nil
}

func (client *Client) Close() error { return client.remote.Close() }

func (client *Client) Respond(ctx context.Context, request llm.Request, _ llm.RequestOptions) (llm.Response, error) {
	body, err := encodeRequest(request)
	if err != nil {
		return llm.Response{}, fmt.Errorf("encode home-llama request: %w", err)
	}
	remote := primitives.DefaultRemoteRequest("llm.homellama", primitives.CorrelationID(uuid.New().String()), client.endpoint)
	remote.Method = http.MethodPost
	remote.Body = body
	remote.Headers = http.Header{
		"Authorization": {"Bearer " + client.apiKey},
		"Content-Type":  {"application/json"},
		"Accept":        {"text/event-stream"},
	}
	remote.ResponseIdleTimeout = 30 * time.Minute
	remote.RetryPolicy.MaxAttempts = client.maxAttempts
	remote.SSE = &primitives.RemoteSSEOptions{MaxFrameSize: 16 << 20}

	events := make(chan primitives.PrimitiveEvent)
	client.remote.SendRequest(ctx, remote, events)
	var stream chatStream
	var status int
	var errorBody []byte
	var parseErr error
	for {
		event := <-events
		switch event.Type {
		case primitives.PrimitiveEventRemoteResponseStarted:
			status = event.Result.(primitives.RemoteResponseStartedResult).StatusCode
			stream, errorBody, parseErr = chatStream{}, nil, nil
		case primitives.PrimitiveEventRemoteOutput:
			data := event.Result.(primitives.RemoteOutputResult).Data
			if status >= 200 && status < 300 {
				if parseErr == nil {
					parseErr = stream.observeWithContext(ctx, bytes.TrimSpace(primitives.SSEData(data)))
				}
			} else if len(errorBody)+len(data) <= 1<<20 {
				errorBody = append(errorBody, data...)
			}
		case primitives.PrimitiveEventCanceled:
			return llm.Response{}, context.Cause(ctx)
		case primitives.PrimitiveEventFailed:
			failure := event.Result.(primitives.PrimitiveFailureResult)
			return llm.Response{}, errors.New(failure.Error)
		case primitives.PrimitiveEventRemoteCompleted:
			if status < 200 || status >= 300 {
				return llm.Response{}, fmt.Errorf("home-llama HTTP %d: %s", status, strings.TrimSpace(string(errorBody)))
			}
			if parseErr != nil {
				return llm.Response{}, fmt.Errorf("decode home-llama stream: %w", parseErr)
			}
			return stream.response()
		}
	}
}

type chatStream struct {
	id, model, finish string
	text              strings.Builder
	calls             map[int]llm.ToolCall
	usage             llm.Usage
	done              bool
}

func (stream *chatStream) observe(data []byte) error {
	return stream.observeWithContext(context.Background(), data)
}

func (stream *chatStream) observeWithContext(ctx context.Context, data []byte) error {
	if stream.done || len(data) == 0 {
		return nil
	}
	if bytes.Equal(data, []byte("[DONE]")) {
		stream.done = true
		return nil
	}
	var chunk struct {
		ID      string         `json:"id"`
		Model   string         `json:"model"`
		Error   jsontext.Value `json:"error"`
		Usage   jsontext.Value `json:"usage"`
		Choices []struct {
			Finish string `json:"finish_reason"`
			Delta  struct {
				Content string `json:"content"`
				Calls   []struct {
					Index    int    `json:"index"`
					ID       string `json:"id"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"delta"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(data, &chunk); err != nil {
		return err
	}
	if len(chunk.Error) > 0 && string(chunk.Error) != "null" {
		return fmt.Errorf("provider error: %s", chunk.Error)
	}
	if chunk.ID != "" {
		stream.id = chunk.ID
	}
	if chunk.Model != "" {
		stream.model = chunk.Model
	}
	if len(chunk.Usage) > 0 && string(chunk.Usage) != "null" {
		var usage struct {
			Input   int64 `json:"prompt_tokens"`
			Output  int64 `json:"completion_tokens"`
			Details struct {
				Cached int64 `json:"cached_tokens"`
			} `json:"prompt_tokens_details"`
		}
		if err := json.Unmarshal(chunk.Usage, &usage); err != nil {
			return err
		}
		stream.usage = llm.Usage{Raw: chunk.Usage, TokenUsage: llm.TokenUsage{
			InputTokens: usage.Input, OutputTokens: usage.Output, CachedInputTokens: usage.Details.Cached,
		}}
	}
	if len(chunk.Choices) == 0 {
		return nil
	}
	choice := chunk.Choices[0]
	if choice.Finish != "" {
		stream.finish = choice.Finish
	}
	stream.text.WriteString(choice.Delta.Content)
	if choice.Delta.Content != "" {
		llm.EmitStreamDelta(ctx, llm.StreamDelta{Kind: llm.StreamDeltaText, Text: choice.Delta.Content})
	}
	for _, delta := range choice.Delta.Calls {
		if delta.Index < 0 {
			return fmt.Errorf("invalid tool index %d", delta.Index)
		}
		if stream.calls == nil {
			stream.calls = make(map[int]llm.ToolCall)
		}
		call := stream.calls[delta.Index]
		if delta.ID != "" {
			call.CallID = delta.ID
		}
		call.Name += delta.Function.Name
		call.Arguments += delta.Function.Arguments
		stream.calls[delta.Index] = call
	}
	return nil
}

func (stream *chatStream) response() (llm.Response, error) {
	if !stream.done || stream.finish == "" {
		return llm.Response{}, fmt.Errorf("home-llama stream ended before completion: %w", io.ErrUnexpectedEOF)
	}
	stop := llm.StopComplete
	switch stream.finish {
	case "length":
		stop = llm.StopMaxOutputTokens
	case "content_filter":
		stop = llm.StopRefused
	case "stop", "tool_calls":
	default:
		return llm.Response{}, fmt.Errorf("unknown home-llama finish reason %q", stream.finish)
	}
	response := llm.Response{ID: stream.id, Stop: stop, Usage: stream.usage}
	if len(response.Usage.Raw) != 0 {
		response.Usage.ByModel = map[string]llm.TokenUsage{stream.model: stream.usage.TokenUsage}
	}
	if stream.text.Len() != 0 {
		response.Output = append(response.Output, llm.Item{Type: llm.ItemMessage,
			Data: llm.Message{Role: llm.RoleAssistant, Text: stream.text.String()}})
	}
	indexes := make([]int, 0, len(stream.calls))
	for index := range stream.calls {
		indexes = append(indexes, index)
	}
	slices.Sort(indexes)
	for _, index := range indexes {
		call := stream.calls[index]
		if call.CallID == "" || call.Name == "" {
			if stop == llm.StopMaxOutputTokens {
				break
			}
			return llm.Response{}, fmt.Errorf("incomplete home-llama tool call at index %d", index)
		}
		if stop == llm.StopMaxOutputTokens && !jsontext.Value(call.Arguments).IsValid() {
			break
		}
		response.Output = append(response.Output, llm.Item{Type: llm.ItemToolCall, Data: call})
	}
	return response, nil
}
