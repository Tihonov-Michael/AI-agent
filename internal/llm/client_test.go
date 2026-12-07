package llm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func serve(t *testing.T, body string, onRequest func(path, auth string, req map[string]any)) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req map[string]any
		json.Unmarshal(raw, &req)
		if onRequest != nil {
			onRequest(r.URL.Path, r.Header.Get("Authorization"), req)
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return New(srv.URL+"/v1/", "ollama", "qwen4")
}

func TestRequestShape(t *testing.T) {
	c := serve(t, `{"choices":[{"message":{"role":"assistant","content":"hi"}}]}`,
		func(path, auth string, req map[string]any) {
			if path != "/v1/chat/completions" {
				t.Errorf("path %q", path)
			}
			if auth != "Bearer ollama" {
				t.Errorf("auth %q", auth)
			}
			if req["model"] != "qwen4" || req["tool_choice"] != "auto" || req["tools"] == nil {
				t.Errorf("request: %v", req)
			}
		})
	tools := []ToolDef{{Type: "function", Function: FunctionDef{Name: "x", Parameters: json.RawMessage(`{"type":"object"}`)}}}
	if _, err := c.Chat(context.Background(), []Message{{Role: "user", Content: "hi"}}, tools); err != nil {
		t.Fatal(err)
	}
}

func TestThinkingFieldIsSeparated(t *testing.T) {
	for _, field := range []string{"thinking", "reasoning", "reasoning_content"} {
		body := `{"choices":[{"message":{"role":"assistant","content":"answer","` + field + `":"deep thoughts"},"finish_reason":"stop"}],"usage":{"prompt_tokens":7}}`
		resp, err := serve(t, body, nil).Chat(context.Background(), nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		c := resp.Choices[0]
		if c.Thinking != "deep thoughts" || c.Message.Content != "answer" {
			t.Fatalf("%s: thinking=%q content=%q", field, c.Thinking, c.Message.Content)
		}
		if resp.Usage.PromptTokens != 7 {
			t.Fatalf("usage lost: %+v", resp.Usage)
		}
	}
}

func TestThinkingIsNeverSentBack(t *testing.T) {
	msg := Message{Role: "assistant", Content: "x"}
	b, _ := json.Marshal(msg)
	if strings.Contains(string(b), "think") || strings.Contains(string(b), "reasoning") {
		t.Fatalf("message must not carry reasoning fields: %s", b)
	}
}

func TestToolCallArgumentsAsString(t *testing.T) {
	body := `{"choices":[{"message":{"role":"assistant","content":"","thinking":"hmm",
		"tool_calls":[{"id":"call_1","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"a.txt\"}"}}]},
		"finish_reason":"tool_calls"}]}`
	resp, err := serve(t, body, nil).Chat(context.Background(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	tc := resp.Choices[0].Message.ToolCalls
	if len(tc) != 1 || tc[0].ID != "call_1" || tc[0].Function.Name != "read_file" || tc[0].Function.Arguments != `{"path":"a.txt"}` {
		t.Fatalf("tool calls: %+v", tc)
	}
}

func TestToolCallArgumentsAsObject(t *testing.T) {
	body := `{"choices":[{"message":{"role":"assistant","tool_calls":[
		{"function":{"name":"shell","arguments":{"command":"echo hi"}}},
		{"function":{"name":"list_dir"}}]}}]}`
	resp, err := serve(t, body, nil).Chat(context.Background(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	tc := resp.Choices[0].Message.ToolCalls
	if len(tc) != 2 {
		t.Fatalf("tool calls: %+v", tc)
	}
	var args struct{ Command string }
	if err := json.Unmarshal([]byte(tc[0].Function.Arguments), &args); err != nil || args.Command != "echo hi" {
		t.Fatalf("object arguments not preserved: %q (%v)", tc[0].Function.Arguments, err)
	}
	if tc[1].Function.Arguments != "" {
		t.Fatalf("missing arguments should be empty, got %q", tc[1].Function.Arguments)
	}
}

func TestHTTPErrorIsReported(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"model not found"}`, http.StatusNotFound)
	}))
	defer srv.Close()
	_, err := New(srv.URL+"/v1", "k", "nope").Chat(context.Background(), nil, nil)
	if err == nil || !strings.Contains(err.Error(), "404") || !strings.Contains(err.Error(), "model not found") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestMetadataIsSentWhenEnabled(t *testing.T) {
	var got map[string]any
	c := serve(t, `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`,
		func(path, auth string, req map[string]any) { got, _ = req["metadata"].(map[string]any) })
	ctx := WithMetadata(context.Background(), map[string]any{"trace_id": "abc", "session_id": "s1"})

	if _, err := c.Chat(ctx, nil, nil); err != nil {
		t.Fatal(err)
	}
	if got["trace_id"] != "abc" || got["session_id"] != "s1" {
		t.Fatalf("metadata missing from the request: %v", got)
	}

	got = nil
	c.SendMetadata = false
	if _, err := c.Chat(ctx, nil, nil); err != nil {
		t.Fatal(err)
	}
	if got != nil {
		t.Fatalf("metadata must not be sent when disabled: %v", got)
	}

	c.SendMetadata = true
	if _, err := c.Chat(context.Background(), nil, nil); err != nil {
		t.Fatal(err)
	}
	if got != nil {
		t.Fatalf("no metadata expected without WithMetadata: %v", got)
	}
}

func TestEmbedderOrdersByIndexAndChecksCount(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/embeddings" || r.Header.Get("Authorization") != "Bearer k" {
			t.Errorf("path %q auth %q", r.URL.Path, r.Header.Get("Authorization"))
		}
		json.NewDecoder(r.Body).Decode(&got)
		io.WriteString(w, `{"data":[{"index":1,"embedding":[0,1]},{"index":0,"embedding":[1,0]}]}`)
	}))
	defer srv.Close()
	e := NewEmbedder(srv.URL+"/v1/", "k", "embed")
	vecs, err := e.Embed(context.Background(), []string{"a", "b"})
	if err != nil {
		t.Fatal(err)
	}
	if got["model"] != "embed" || vecs[0][0] != 1 || vecs[1][1] != 1 {
		t.Fatalf("request %v, vectors %v", got, vecs)
	}
	if _, err := e.Embed(context.Background(), []string{"a", "b", "c"}); err == nil {
		t.Fatal("a wrong vector count must be an error")
	}
}

func TestEmbedderReportsHTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"model not found"}`, http.StatusNotFound)
	}))
	defer srv.Close()
	_, err := NewEmbedder(srv.URL, "", "x").Embed(context.Background(), []string{"a"})
	if err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("unexpected error: %v", err)
	}
}
