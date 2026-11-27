package acpcli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"strconv"
	"sync"
	"sync/atomic"
)

type rpcEnvelope struct {
	JSONRPC string         `json:"jsonrpc"`
	ID      jsontext.Value `json:"id"`
	Method  string         `json:"method"`
	Params  jsontext.Value `json:"params"`
	Result  jsontext.Value `json:"result"`
	Error   *RPCError      `json:"error"`
}

type rpcOutboundRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      string `json:"id"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitzero"`
}

type rpcOutboundResponse struct {
	JSONRPC string         `json:"jsonrpc"`
	ID      jsontext.Value `json:"id"`
	Result  any            `json:"result,omitzero"`
	Error   *RPCError      `json:"error,omitzero"`
}

type rpcOutboundNotification struct {
	JSONRPC string `json:"jsonrpc"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitzero"`
}

type rpcInboundResponse struct {
	Result jsontext.Value
	Error  *RPCError
}

// rpcHandler handles incoming JSON-RPC 2.0 requests and notifications.
type rpcHandler interface {
	HandleRequest(ctx context.Context, method string, params jsontext.Value) (any, *RPCError)
	HandleNotification(ctx context.Context, method string, params jsontext.Value)
}

// rpcConn is a bidirectional newline-delimited JSON-RPC 2.0 transport.
type rpcConn struct {
	input   io.Reader
	output  io.Writer
	stderr  io.Writer
	handler rpcHandler

	writeMu sync.Mutex

	pendingMu sync.Mutex
	pending   map[string]chan rpcInboundResponse
	nextReqID atomic.Int64

	inflightMu sync.Mutex
	inflight   map[string]context.CancelFunc

	wg sync.WaitGroup
}

func newRPCConn(input io.Reader, output, stderr io.Writer, handler rpcHandler) *rpcConn {
	return &rpcConn{
		input:    input,
		output:   output,
		stderr:   stderr,
		handler:  handler,
		pending:  make(map[string]chan rpcInboundResponse),
		inflight: make(map[string]context.CancelFunc),
	}
}

// Serve reads JSON-RPC lines from input until EOF or ctx cancellation,
// dispatching requests/notifications and waiting for all in-flight turns to exit.
func (c *rpcConn) Serve(ctx context.Context) error {
	serveCtx, cancelServe := context.WithCancel(ctx)
	defer cancelServe()
	defer c.wg.Wait()
	defer c.cancelAllInflight()

	lines := make(chan readLineResult)
	go func() {
		defer close(lines)
		reader := bufio.NewReaderSize(c.input, 64*1024)
		for {
			line, err := reader.ReadBytes('\n')
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 {
				select {
				case lines <- readLineResult{line: bytes.Clone(trimmed)}:
				case <-serveCtx.Done():
					return
				}
			}
			if err != nil {
				if !errors.Is(err, io.EOF) {
					select {
					case lines <- readLineResult{err: err}:
					case <-serveCtx.Done():
					}
				}
				return
			}
		}
	}()

	for {
		select {
		case <-ctx.Done():
			cancelServe()
			return ctx.Err()
		case item, open := <-lines:
			if !open {
				cancelServe()
				return nil
			}
			if item.err != nil {
				cancelServe()
				return fmt.Errorf("read acp input: %w", item.err)
			}
			c.dispatchLine(serveCtx, item.line)
		}
	}
}

type readLineResult struct {
	line []byte
	err  error
}

func (c *rpcConn) dispatchLine(ctx context.Context, line []byte) {
	var msg rpcEnvelope
	if err := json.Unmarshal(line, &msg); err != nil {
		_ = c.writeError(jsontext.Value("null"), newRPCError(ErrCodeParse, fmt.Sprintf("invalid JSON: %v", err)))
		return
	}
	if msg.JSONRPC != "2.0" {
		id := msg.ID
		if len(bytes.TrimSpace(id)) == 0 {
			id = jsontext.Value("null")
		}
		_ = c.writeError(id, newRPCError(ErrCodeInvalidRequest, `jsonrpc must be "2.0"`))
		return
	}

	hasID, idKey, validID := canonicalIDKey(msg.ID)
	if !validID {
		_ = c.writeError(jsontext.Value("null"), newRPCError(ErrCodeInvalidRequest, "request id must be a string or integer"))
		return
	}

	// Response to an agent->client request (e.g. session/request_permission).
	if msg.Method == "" {
		if !hasID {
			return
		}
		c.deliverResponse(idKey, rpcInboundResponse{Result: msg.Result, Error: msg.Error})
		return
	}

	// Notification (no ID).
	if !hasID {
		c.handleNotification(ctx, msg.Method, msg.Params)
		return
	}

	// Request (has ID). Long-running session/prompt runs in a tracked goroutine so
	// stdin remains responsive to session/cancel, $/cancel_request, and permission replies.
	if msg.Method == "session/prompt" {
		reqCtx, cancelReq := context.WithCancel(ctx)
		c.registerInflight(idKey, cancelReq)
		c.wg.Go(func() {
			defer func() {
				cancelReq()
				c.unregisterInflight(idKey)
			}()
			result, rpcErr := c.handler.HandleRequest(reqCtx, msg.Method, msg.Params)
			if rpcErr != nil {
				_ = c.writeError(msg.ID, rpcErr)
				return
			}
			_ = c.writeResult(msg.ID, result)
		})
		return
	}

	result, rpcErr := c.handler.HandleRequest(ctx, msg.Method, msg.Params)
	if rpcErr != nil {
		_ = c.writeError(msg.ID, rpcErr)
		return
	}
	_ = c.writeResult(msg.ID, result)
}

func (c *rpcConn) handleNotification(ctx context.Context, method string, params jsontext.Value) {
	if method == "$/cancel_request" {
		var cancelParams CancelRequestNotification
		if err := json.Unmarshal(params, &cancelParams); err == nil {
			if hasID, idKey, valid := canonicalIDKey(cancelParams.RequestID); hasID && valid {
				c.cancelInflight(idKey)
			}
		}
	}
	c.handler.HandleNotification(ctx, method, params)
}

// Notify sends a JSON-RPC 2.0 notification from agent to client.
func (c *rpcConn) Notify(method string, params any) error {
	payload := rpcOutboundNotification{
		JSONRPC: "2.0",
		Method:  method,
		Params:  params,
	}
	return c.writeJSONLine(payload)
}

// Call sends a JSON-RPC 2.0 request from agent to client and waits for its response.
func (c *rpcConn) Call(ctx context.Context, method string, params any, destination any) error {
	id := "ua-" + strconv.FormatInt(c.nextReqID.Add(1), 10)
	idKey := "s:" + id
	ch := make(chan rpcInboundResponse, 1)

	c.pendingMu.Lock()
	c.pending[idKey] = ch
	c.pendingMu.Unlock()

	defer func() {
		c.pendingMu.Lock()
		delete(c.pending, idKey)
		c.pendingMu.Unlock()
	}()

	req := rpcOutboundRequest{
		JSONRPC: "2.0",
		ID:      id,
		Method:  method,
		Params:  params,
	}
	if err := c.writeJSONLine(req); err != nil {
		return err
	}

	select {
	case <-ctx.Done():
		return ctx.Err()
	case resp := <-ch:
		if resp.Error != nil {
			return resp.Error
		}
		if destination != nil && len(bytes.TrimSpace(resp.Result)) > 0 {
			if err := json.Unmarshal(resp.Result, destination); err != nil {
				return fmt.Errorf("decode %s response: %w", method, err)
			}
		}
		return nil
	}
}

func (c *rpcConn) deliverResponse(idKey string, resp rpcInboundResponse) {
	c.pendingMu.Lock()
	ch, ok := c.pending[idKey]
	if ok {
		delete(c.pending, idKey)
	}
	c.pendingMu.Unlock()
	if ok {
		ch <- resp
	}
}

func (c *rpcConn) registerInflight(idKey string, cancel context.CancelFunc) {
	c.inflightMu.Lock()
	c.inflight[idKey] = cancel
	c.inflightMu.Unlock()
}

func (c *rpcConn) unregisterInflight(idKey string) {
	c.inflightMu.Lock()
	delete(c.inflight, idKey)
	c.inflightMu.Unlock()
}

func (c *rpcConn) cancelInflight(idKey string) {
	c.inflightMu.Lock()
	cancel := c.inflight[idKey]
	c.inflightMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (c *rpcConn) cancelAllInflight() {
	c.inflightMu.Lock()
	cancels := make([]context.CancelFunc, 0, len(c.inflight))
	for _, cancel := range c.inflight {
		cancels = append(cancels, cancel)
	}
	c.inflightMu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

func (c *rpcConn) writeResult(id jsontext.Value, result any) error {
	if result == nil {
		result = struct{}{}
	}
	return c.writeJSONLine(rpcOutboundResponse{
		JSONRPC: "2.0",
		ID:      bytes.Clone(bytes.TrimSpace(id)),
		Result:  result,
	})
}

func (c *rpcConn) writeError(id jsontext.Value, rpcErr *RPCError) error {
	trimmedID := bytes.TrimSpace(id)
	if len(trimmedID) == 0 {
		trimmedID = jsontext.Value("null")
	}
	return c.writeJSONLine(rpcOutboundResponse{
		JSONRPC: "2.0",
		ID:      bytes.Clone(trimmedID),
		Error:   rpcErr,
	})
}

func (c *rpcConn) writeJSONLine(value any) error {
	encoded, err := json.Marshal(value)
	if err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if _, err := c.output.Write(append(encoded, '\n')); err != nil {
		return err
	}
	if flusher, ok := c.output.(interface{ Flush() error }); ok {
		_ = flusher.Flush()
	}
	return nil
}

// canonicalIDKey normalizes JSON-RPC IDs (string or integer) into a distinct key.
// An absent or null ID returns hasID=false, valid=true.
func canonicalIDKey(raw jsontext.Value) (hasID bool, key string, valid bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return false, "", true
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err == nil {
		return true, "s:" + s, true
	}
	var n int64
	if err := json.Unmarshal(trimmed, &n); err == nil {
		return true, "n:" + strconv.FormatInt(n, 10), true
	}
	return true, "", false
}
