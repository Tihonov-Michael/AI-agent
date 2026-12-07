// Package llm is a minimal client for an OpenAI-compatible chat completions
// endpoint. In this project the endpoint is always the LLM gateway (LiteLLM
// Proxy); nothing calls a model provider directly.
package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"
)

type FunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"` // JSON object encoded as a string
}

// UnmarshalJSON accepts "arguments" both as a JSON string (the OpenAI format)
// and as a plain JSON object, which some servers return. Either way
// Arguments ends up as the JSON text of the object.
func (f *FunctionCall) UnmarshalJSON(b []byte) error {
	var raw struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	f.Name = raw.Name
	f.Arguments = ""
	args := bytes.TrimSpace(raw.Arguments)
	switch {
	case len(args) == 0 || string(args) == "null":
	case args[0] == '"':
		return json.Unmarshal(args, &f.Arguments)
	default:
		f.Arguments = string(args)
	}
	return nil
}

type ToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function FunctionCall `json:"function"`
}

// Message is one chat message. Roles: system, user, assistant, tool.
type Message struct {
	Role       string     `json:"role"`
	Content    string     `json:"content,omitempty"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
}

type FunctionDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"` // JSON Schema
}

type ToolDef struct {
	Type     string      `json:"type"`
	Function FunctionDef `json:"function"`
}

type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

type Choice struct {
	Message      Message
	FinishReason string
	// Thinking is the model's reasoning, if the server returned it separately.
	// It is for logging only: it is never put into Message, so it is never
	// sent back to the model and never mixed with the final answer.
	Thinking string
}

type Response struct {
	Choices []Choice
	Usage   Usage
}

// wireMessage is the response message as servers send it: the standard fields
// plus the places where reasoning models put their thinking (Ollama uses
// "thinking" or "reasoning", other servers "reasoning_content").
type wireMessage struct {
	Message
	Thinking         string `json:"thinking"`
	Reasoning        string `json:"reasoning"`
	ReasoningContent string `json:"reasoning_content"`
}

type wireResponse struct {
	Choices []struct {
		Message      wireMessage `json:"message"`
		FinishReason string      `json:"finish_reason"`
	} `json:"choices"`
	Usage Usage `json:"usage"`
}

func (w wireResponse) toResponse() *Response {
	out := &Response{Usage: w.Usage}
	for _, c := range w.Choices {
		thinking := c.Message.Thinking
		if thinking == "" {
			thinking = c.Message.Reasoning
		}
		if thinking == "" {
			thinking = c.Message.ReasoningContent
		}
		out.Choices = append(out.Choices, Choice{
			Message:      c.Message.Message,
			FinishReason: c.FinishReason,
			Thinking:     thinking,
		})
	}
	return out
}

type chatRequest struct {
	Model      string         `json:"model"`
	Messages   []Message      `json:"messages"`
	Tools      []ToolDef      `json:"tools,omitempty"`
	ToolChoice string         `json:"tool_choice,omitempty"`
	Metadata   map[string]any `json:"metadata,omitempty"` // read by the gateway for tracing
}

type metadataKey struct{}

// WithMetadata attaches tracing metadata (trace_id, session_id,
// generation_name, ...) to the calls made with the returned context. The
// gateway forwards it to its observability backend.
func WithMetadata(ctx context.Context, m map[string]any) context.Context {
	return context.WithValue(ctx, metadataKey{}, m)
}

type Client struct {
	BaseURL string // e.g. http://localhost:4000/v1
	APIKey  string
	Model   string // model alias configured in the gateway
	HTTP    *http.Client
	// SendMetadata controls whether metadata from WithMetadata is put into the
	// request. Turn it off for servers that reject unknown request fields.
	SendMetadata bool
}

func New(baseURL, apiKey, model string) *Client {
	return &Client{
		BaseURL:      strings.TrimRight(baseURL, "/"),
		APIKey:       apiKey,
		Model:        model,
		SendMetadata: true,
		// Local reasoning models can be slow, so the timeout is generous.
		HTTP: &http.Client{Timeout: 15 * time.Minute},
	}
}

// Chat sends the conversation (and optional tool definitions) to the gateway.
func (c *Client) Chat(ctx context.Context, msgs []Message, tools []ToolDef) (*Response, error) {
	req := chatRequest{Model: c.Model, Messages: msgs, Tools: tools}
	if len(tools) > 0 {
		req.ToolChoice = "auto"
	}
	if c.SendMetadata {
		if m, ok := ctx.Value(metadataKey{}).(map[string]any); ok && len(m) > 0 {
			req.Metadata = m
		}
	}
	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("encode request: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if c.APIKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+c.APIKey)
	}
	resp, err := c.HTTP.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("gateway request failed: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, fmt.Errorf("read gateway response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gateway returned %d: %s", resp.StatusCode, snippet(data, 500))
	}
	var wire wireResponse
	if err := json.Unmarshal(data, &wire); err != nil {
		return nil, fmt.Errorf("decode gateway response: %w (body: %s)", err, snippet(data, 200))
	}
	if len(wire.Choices) == 0 {
		return nil, fmt.Errorf("gateway returned no choices: %s", snippet(data, 200))
	}
	return wire.toResponse(), nil
}

func snippet(b []byte, n int) string {
	s := strings.TrimSpace(string(b))
	if len(s) > n {
		s = s[:n] + "..."
	}
	return s
}

// Embedder calls the OpenAI-compatible /embeddings endpoint of the gateway.
type Embedder struct {
	BaseURL string
	APIKey  string
	Model   string // embedding model alias configured in the gateway
	HTTP    *http.Client
}

func NewEmbedder(baseURL, apiKey, model string) *Embedder {
	return &Embedder{
		BaseURL: strings.TrimRight(baseURL, "/"),
		APIKey:  apiKey,
		Model:   model,
		HTTP:    &http.Client{Timeout: 2 * time.Minute},
	}
}

// Name is the model alias; stored with every vector so that vectors of
// different models are never compared.
func (e *Embedder) Name() string { return e.Model }

// Embed returns one vector per input text, in the same order.
func (e *Embedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	body, err := json.Marshal(map[string]any{"model": e.Model, "input": texts})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.BaseURL+"/embeddings", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if e.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+e.APIKey)
	}
	resp, err := e.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("embeddings request failed: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, fmt.Errorf("read embeddings response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("embeddings: gateway returned %d: %s", resp.StatusCode, snippet(data, 500))
	}
	var out struct {
		Data []struct {
			Index     int       `json:"index"`
			Embedding []float32 `json:"embedding"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("decode embeddings: %w (body: %s)", err, snippet(data, 200))
	}
	if len(out.Data) != len(texts) {
		return nil, fmt.Errorf("embeddings: expected %d vectors, got %d", len(texts), len(out.Data))
	}
	sort.SliceStable(out.Data, func(i, j int) bool { return out.Data[i].Index < out.Data[j].Index })
	vecs := make([][]float32, len(texts))
	for i, d := range out.Data {
		if len(d.Embedding) == 0 {
			return nil, fmt.Errorf("embeddings: empty vector for input %d", i)
		}
		vecs[i] = d.Embedding
	}
	return vecs, nil
}
