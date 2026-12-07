// Package mcp is a Model Context Protocol client over the stdio transport.
//
// It speaks both protocol "eras": the stateless revision 2026-07-28 (no
// handshake, metadata in every request, discovery via server/discover) and the
// older revisions up to 2025-11-25 (initialize handshake). On connect it probes
// with server/discover and falls back to initialize, as the stdio binding of
// the specification recommends.
package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	modernVersion = "2026-07-28"
	legacyVersion = "2025-11-25"
	clientName    = "assistant"
	clientVersion = "0.1"

	// How long a server may stay silent on the server/discover probe before
	// the client assumes it is a legacy server and sends initialize.
	probeTimeout = 30 * time.Second

	codeUnsupportedVersion = -32022
)

var legacyVersions = map[string]bool{
	"2025-11-25": true, "2025-06-18": true, "2025-03-26": true, "2024-11-05": true,
}

// errServerExited marks failures caused by the server process going away.
var errServerExited = errors.New("MCP server exited")

// RPCError is a JSON-RPC error object returned by a server.
type RPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *RPCError) Error() string { return fmt.Sprintf("MCP error %d: %s", e.Code, e.Message) }

// Tool is a tool as advertised by a server.
type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
}

type response struct {
	result json.RawMessage
	rpcErr *RPCError
	fail   error
}

// Client is one connection to one MCP server process.
type Client struct {
	name   string
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stderr *tailBuffer

	wmu    sync.Mutex // serializes writes to stdin
	nextID atomic.Int64

	pmu     sync.Mutex // guards pending, closed, doneErr
	pending map[int64]chan response
	closed  bool
	doneErr error
	done    chan struct{} // closed when the process has exited and output is drained

	modern       atomic.Bool
	serverName   string
	serverVer    string
	instructions string
}

// Connect starts the server process and completes the protocol handshake.
func Connect(ctx context.Context, name string, spec ServerSpec) (*Client, error) {
	cmd := exec.Command(spec.Command, spec.Args...)
	cmd.Env = append(os.Environ(), envList(spec.Env)...)
	if spec.Cwd != "" {
		cmd.Dir = spec.Cwd
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	tail := &tailBuffer{max: 4096}
	cmd.Stderr = tail
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("cannot start %q: %w", spec.Command, err)
	}
	c := &Client{
		name:    name,
		cmd:     cmd,
		stdin:   stdin,
		stderr:  tail,
		pending: map[int64]chan response{},
		done:    make(chan struct{}),
	}
	go c.readLoop(stdout)
	if err := c.handshake(ctx); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

// Modern reports whether the server was reached with the stateless protocol.
func (c *Client) Modern() bool { return c.modern.Load() }

// Info returns the server's self-reported name and version, if known.
func (c *Client) Info() (name, version string) { return c.serverName, c.serverVer }

// Instructions returns the usage hints the server sent, if any.
func (c *Client) Instructions() string { return c.instructions }

func (c *Client) handshake(ctx context.Context) error {
	pctx, cancel := context.WithTimeout(ctx, probeTimeout)
	res, err := c.rawCall(pctx, "server/discover", c.withMeta(nil))
	cancel()
	if err == nil {
		return c.finishModern(res)
	}
	var rpcErr *RPCError
	switch {
	case errors.Is(err, errServerExited):
		return err
	case ctx.Err() != nil:
		return ctx.Err()
	case errors.As(err, &rpcErr) && rpcErr.Code == codeUnsupportedVersion:
		supported := supportedFromError(rpcErr)
		if !anyLegacy(supported) {
			return fmt.Errorf("server supports only protocol versions %v; this client speaks %s and legacy versions up to %s",
				supported, modernVersion, legacyVersion)
		}
	}
	// Any other error, or no answer: treat it as a legacy server.
	return c.legacyHandshake(ctx)
}

func (c *Client) finishModern(raw json.RawMessage) error {
	var res struct {
		SupportedVersions []string       `json:"supportedVersions"`
		Instructions      string         `json:"instructions"`
		Meta              map[string]any `json:"_meta"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return fmt.Errorf("bad server/discover result: %w", err)
	}
	ok := false
	for _, v := range res.SupportedVersions {
		if v == modernVersion {
			ok = true
		}
	}
	if !ok {
		return fmt.Errorf("server does not support protocol %s (supports %v)", modernVersion, res.SupportedVersions)
	}
	if info, ok := res.Meta["io.modelcontextprotocol/serverInfo"].(map[string]any); ok {
		c.serverName, _ = info["name"].(string)
		c.serverVer, _ = info["version"].(string)
	}
	c.instructions = res.Instructions
	c.modern.Store(true)
	return nil
}

func (c *Client) legacyHandshake(ctx context.Context) error {
	raw, err := c.rawCall(ctx, "initialize", map[string]any{
		"protocolVersion": legacyVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": clientName, "version": clientVersion},
	})
	if err != nil {
		return fmt.Errorf("initialize failed: %w", err)
	}
	var res struct {
		ProtocolVersion string `json:"protocolVersion"`
		ServerInfo      struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"serverInfo"`
		Instructions string `json:"instructions"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return fmt.Errorf("bad initialize result: %w", err)
	}
	if !legacyVersions[res.ProtocolVersion] {
		return fmt.Errorf("server answered with unsupported protocol version %q", res.ProtocolVersion)
	}
	c.serverName, c.serverVer, c.instructions = res.ServerInfo.Name, res.ServerInfo.Version, res.Instructions
	return c.notify("notifications/initialized", nil)
}

func supportedFromError(e *RPCError) []string {
	var data struct {
		Supported []string `json:"supported"`
	}
	_ = json.Unmarshal(e.Data, &data)
	return data.Supported
}

func anyLegacy(versions []string) bool {
	for _, v := range versions {
		if legacyVersions[v] {
			return true
		}
	}
	return false
}

// withMeta adds the per-request metadata required by the stateless protocol.
func (c *Client) withMeta(params map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range params {
		out[k] = v
	}
	out["_meta"] = map[string]any{
		"io.modelcontextprotocol/protocolVersion":    modernVersion,
		"io.modelcontextprotocol/clientInfo":         map[string]any{"name": clientName, "version": clientVersion},
		"io.modelcontextprotocol/clientCapabilities": map[string]any{},
	}
	return out
}

// request is a call after the handshake: metadata is added when needed.
func (c *Client) request(ctx context.Context, method string, params map[string]any) (json.RawMessage, error) {
	if c.modern.Load() {
		params = c.withMeta(params)
	}
	return c.rawCall(ctx, method, params)
}

func (c *Client) rawCall(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := c.nextID.Add(1)
	ch := make(chan response, 1)
	c.pmu.Lock()
	if c.closed {
		err := c.doneErr
		c.pmu.Unlock()
		return nil, err
	}
	c.pending[id] = ch
	c.pmu.Unlock()

	msg := map[string]any{"jsonrpc": "2.0", "id": id, "method": method}
	if params != nil {
		msg["params"] = params
	}
	if err := c.send(msg); err != nil {
		c.dropPending(id)
		return nil, err
	}
	select {
	case r := <-ch:
		switch {
		case r.fail != nil:
			return nil, r.fail
		case r.rpcErr != nil:
			return nil, r.rpcErr
		}
		return r.result, nil
	case <-ctx.Done():
		c.dropPending(id)
		_ = c.notify("notifications/cancelled", map[string]any{"requestId": id, "reason": "client cancelled the request"})
		return nil, ctx.Err()
	}
}

func (c *Client) dropPending(id int64) {
	c.pmu.Lock()
	delete(c.pending, id)
	c.pmu.Unlock()
}

func (c *Client) notify(method string, params any) error {
	msg := map[string]any{"jsonrpc": "2.0", "method": method}
	if params != nil {
		msg["params"] = params
	}
	return c.send(msg)
}

// send writes one JSON message followed by a newline (the stdio framing).
func (c *Client) send(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if _, err := c.stdin.Write(b); err != nil {
		return fmt.Errorf("write to MCP server %q failed: %w%s", c.name, err, c.stderrSuffix())
	}
	return nil
}

type message struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Result json.RawMessage `json:"result"`
	Error  *RPCError       `json:"error"`
}

func (c *Client) readLoop(r io.Reader) {
	br := bufio.NewReaderSize(r, 1<<20)
	for {
		line, err := br.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			c.handleLine(line)
		}
		if err != nil {
			c.finish()
			return
		}
	}
}

func (c *Client) handleLine(line []byte) {
	var m message
	if err := json.Unmarshal(line, &m); err != nil {
		// Some servers print banners to stdout; keep them for diagnostics.
		c.stderr.Write([]byte("stdout: " + strings.TrimSpace(string(line)) + "\n"))
		return
	}
	switch {
	case m.Method != "" && len(m.ID) > 0: // request from the server
		if m.Method == "ping" {
			_ = c.send(map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": map[string]any{}})
		} else {
			_ = c.send(map[string]any{"jsonrpc": "2.0", "id": m.ID,
				"error": map[string]any{"code": -32601, "message": "method not supported by this client"}})
		}
	case m.Method != "": // notification: progress, logs, list_changed ... ignored
	default:
		id, ok := parseID(m.ID)
		if !ok {
			return
		}
		c.pmu.Lock()
		ch := c.pending[id]
		delete(c.pending, id)
		c.pmu.Unlock()
		if ch != nil {
			ch <- response{result: m.Result, rpcErr: m.Error}
		}
	}
}

// finish runs when the server's stdout ends: collect the exit status and fail
// every call that is still waiting.
func (c *Client) finish() {
	reason := "exited"
	if err := c.cmd.Wait(); err != nil {
		reason = err.Error()
	}
	failure := fmt.Errorf("%w: %q %s%s", errServerExited, c.name, reason, c.stderrSuffix())
	c.pmu.Lock()
	c.closed = true
	c.doneErr = failure
	for id, ch := range c.pending {
		ch <- response{fail: failure}
		delete(c.pending, id)
	}
	c.pmu.Unlock()
	close(c.done)
}

func (c *Client) stderrSuffix() string {
	s := strings.TrimSpace(c.stderr.String())
	if s == "" {
		return ""
	}
	if len(s) > 500 {
		s = "..." + s[len(s)-500:]
	}
	return "; server output: " + s
}

func parseID(raw json.RawMessage) (int64, bool) {
	n, err := strconv.ParseInt(strings.Trim(strings.TrimSpace(string(raw)), `"`), 10, 64)
	return n, err == nil
}

// ListTools returns all tools of the server, following pagination.
func (c *Client) ListTools(ctx context.Context) ([]Tool, error) {
	var all []Tool
	cursor := ""
	for page := 0; page < 50; page++ {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		raw, err := c.request(ctx, "tools/list", params)
		if err != nil {
			return nil, fmt.Errorf("tools/list: %w", err)
		}
		var res struct {
			Tools      []Tool `json:"tools"`
			NextCursor string `json:"nextCursor"`
		}
		if err := json.Unmarshal(raw, &res); err != nil {
			return nil, fmt.Errorf("tools/list: bad result: %w", err)
		}
		all = append(all, res.Tools...)
		if res.NextCursor == "" {
			return all, nil
		}
		cursor = res.NextCursor
	}
	return nil, errors.New("tools/list: too many pages")
}

type contentItem struct {
	Type     string `json:"type"`
	Text     string `json:"text"`
	MimeType string `json:"mimeType"`
	Data     string `json:"data"`
	URI      string `json:"uri"`
	Name     string `json:"name"`
	Resource *struct {
		URI  string `json:"uri"`
		Text string `json:"text"`
	} `json:"resource"`
}

// CallTool runs a tool and returns its result as text. A tool-level failure
// (isError) is returned as an error whose message is the tool's own text, so
// the model can read it and correct the call.
func (c *Client) CallTool(ctx context.Context, name string, args json.RawMessage) (string, error) {
	arguments := json.RawMessage(`{}`)
	if t := bytes.TrimSpace(args); len(t) > 0 && string(t) != "null" {
		if t[0] != '{' {
			return "", errors.New("tool arguments must be a JSON object")
		}
		arguments = t
	}
	raw, err := c.request(ctx, "tools/call", map[string]any{"name": name, "arguments": arguments})
	if err != nil {
		return "", err
	}
	var res struct {
		ResultType        string          `json:"resultType"`
		Content           []contentItem   `json:"content"`
		IsError           bool            `json:"isError"`
		StructuredContent json.RawMessage `json:"structuredContent"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return "", fmt.Errorf("bad tools/call result: %w", err)
	}
	if res.ResultType == "input_required" {
		return "", errors.New("the server asked for additional input from the user, which this client does not support")
	}
	text := formatContent(res.Content)
	if text == "" && len(res.StructuredContent) > 0 && string(res.StructuredContent) != "null" {
		text = string(res.StructuredContent)
	}
	if res.IsError {
		if text == "" {
			text = "the tool reported an error without a message"
		}
		return "", errors.New(text)
	}
	return text, nil
}

func formatContent(items []contentItem) string {
	var parts []string
	for _, it := range items {
		switch it.Type {
		case "text":
			parts = append(parts, it.Text)
		case "image", "audio":
			parts = append(parts, fmt.Sprintf("[%s: %s, %d bytes of base64 data not shown]", it.Type, it.MimeType, len(it.Data)))
		case "resource_link":
			parts = append(parts, fmt.Sprintf("[resource link: %s %s]", it.Name, it.URI))
		case "resource":
			if it.Resource != nil && it.Resource.Text != "" {
				parts = append(parts, it.Resource.Text)
			} else if it.Resource != nil {
				parts = append(parts, "[resource: "+it.Resource.URI+"]")
			}
		}
	}
	return strings.Join(parts, "\n")
}

// Close asks the server to stop by closing its stdin, then kills it if it
// does not exit in time.
func (c *Client) Close() {
	_ = c.stdin.Close()
	select {
	case <-c.done:
		return
	case <-time.After(3 * time.Second):
	}
	if c.cmd.Process != nil {
		_ = c.cmd.Process.Kill()
	}
	select {
	case <-c.done:
	case <-time.After(2 * time.Second):
	}
}

// tailBuffer keeps the last max bytes written to it (server stderr).
type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.max {
		t.buf = t.buf[len(t.buf)-t.max:]
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.ToValidUTF8(string(t.buf), "")
}
