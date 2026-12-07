package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"assistant/internal/llm"
	"assistant/internal/tools"
)

// fakeGateway answers like an OpenAI-compatible endpoint. reply gets the
// decoded request and returns the assistant message to send back.
func fakeGateway(t *testing.T, reply func(req llm.Message, all []llm.Message, hasTools bool) llm.Message) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []llm.Message   `json:"messages"`
			Tools    json.RawMessage `json:"tools"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		last := body.Messages[len(body.Messages)-1]
		msg := reply(last, body.Messages, len(body.Tools) > 0)
		msg.Role = "assistant"
		json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": msg, "finish_reason": "stop"}},
		})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestLoopCallsToolThenAnswers(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("hello world\n"), 0o644)
	paths, _ := tools.NewPaths(dir)
	reg := tools.NewRegistry()
	tools.RegisterFS(reg, paths)

	srv := fakeGateway(t, func(last llm.Message, all []llm.Message, hasTools bool) llm.Message {
		if last.Role == "tool" {
			if !strings.Contains(last.Content, "hello world") {
				t.Errorf("tool result did not reach the model: %q", last.Content)
			}
			return llm.Message{Content: "The file says hello world."}
		}
		if !hasTools {
			t.Error("tool definitions were not sent")
		}
		return llm.Message{ToolCalls: []llm.ToolCall{{
			ID:       "c1",
			Type:     "function",
			Function: llm.FunctionCall{Name: "read_file", Arguments: `{"path":"hello.txt"}`},
		}}}
	})

	ag := New(llm.New(srv.URL, "", "main"), reg, "system prompt", DefaultConfig(), nil)
	got, err := ag.Run(context.Background(), "what is in hello.txt?")
	if err != nil {
		t.Fatal(err)
	}
	if got != "The file says hello world." {
		t.Fatalf("answer: %q", got)
	}
	roles := []string{}
	for _, m := range ag.Messages() {
		roles = append(roles, m.Role)
	}
	want := "system,user,assistant,tool,assistant"
	if strings.Join(roles, ",") != want {
		t.Fatalf("history roles %v, want %s", roles, want)
	}
}

func TestUnknownToolDoesNotCrashLoop(t *testing.T) {
	reg := tools.NewRegistry()
	calls := 0
	srv := fakeGateway(t, func(last llm.Message, all []llm.Message, hasTools bool) llm.Message {
		calls++
		if last.Role == "tool" {
			if !strings.Contains(last.Content, "unknown tool") {
				t.Errorf("expected an error result, got %q", last.Content)
			}
			return llm.Message{Content: "ok"}
		}
		return llm.Message{ToolCalls: []llm.ToolCall{{
			Function: llm.FunctionCall{Name: "nope", Arguments: ""},
		}}}
	})
	ag := New(llm.New(srv.URL, "", "main"), reg, "sys", DefaultConfig(), nil)
	if _, err := ag.Run(context.Background(), "hi"); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("expected 2 model calls, got %d", calls)
	}
	// The generated tool call id must be present on both sides.
	msgs := ag.Messages()
	if msgs[2].ToolCalls[0].ID == "" || msgs[3].ToolCallID != msgs[2].ToolCalls[0].ID {
		t.Fatalf("tool call ids are not linked: %+v %+v", msgs[2], msgs[3])
	}
}

func TestCompaction(t *testing.T) {
	summarizerCalls := 0
	srv := fakeGateway(t, func(last llm.Message, all []llm.Message, hasTools bool) llm.Message {
		if strings.Contains(all[0].Content, "conversation compactor") {
			summarizerCalls++
			return llm.Message{Content: "SUMMARY-TEXT"}
		}
		return llm.Message{Content: "ok"}
	})
	cfg := Config{ContextLimit: 400, CompactRatio: 0.5, KeepTurns: 1, MaxSteps: 5}
	ag := New(llm.New(srv.URL, "", "main"), tools.NewRegistry(), "sys", cfg, nil)

	long := strings.Repeat("word ", 60) // ~300 bytes
	for i := 0; i < 4; i++ {
		if _, err := ag.Run(context.Background(), long); err != nil {
			t.Fatal(err)
		}
	}
	if summarizerCalls == 0 {
		t.Fatal("compaction never happened")
	}
	msgs := ag.Messages()
	if msgs[0].Role != "system" || msgs[1].Role != "user" {
		t.Fatalf("history shape broken: %v / %v", msgs[0].Role, msgs[1].Role)
	}
	if !strings.Contains(msgs[1].Content, "SUMMARY-TEXT") {
		t.Fatalf("summary was not merged into the first user message: %q", msgs[1].Content)
	}
	if len(msgs) >= 9 {
		t.Fatalf("history was not shortened: %d messages", len(msgs))
	}
}

func TestCutIndexDoesNotSplitToolCalls(t *testing.T) {
	ag := &Agent{Cfg: Config{KeepTurns: 1}}
	ag.msgs = []llm.Message{
		{Role: "system"},
		{Role: "user"}, {Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "1"}}}, {Role: "tool", ToolCallID: "1"}, {Role: "assistant"},
		{Role: "user"}, {Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "2"}}}, {Role: "tool", ToolCallID: "2"},
	}
	if cut := ag.cutIndex(); cut != 5 {
		t.Fatalf("cut=%d, want 5 (start of the last user turn)", cut)
	}
}

func TestStripThink(t *testing.T) {
	if got := stripThink("<think>\nreasoning\n</think>\n\nAnswer"); got != "Answer" {
		t.Fatalf("got %q", got)
	}
}

func TestSplitThink(t *testing.T) {
	cases := []struct{ in, answer, thinking string }{
		{"<think>a</think>Answer", "Answer", "a"},
		{"reasoning without opening tag</think>\n\nAnswer", "Answer", "reasoning without opening tag"},
		{"Answer<think>cut off", "Answer", "cut off"},
		{"Plain answer", "Plain answer", ""},
		{"<think>one</think>mid<think>two</think>end", "midend", "one\ntwo"},
	}
	for _, c := range cases {
		a, th := splitThink(c.in)
		if a != c.answer || th != c.thinking {
			t.Errorf("splitThink(%q) = %q, %q; want %q, %q", c.in, a, th, c.answer, c.thinking)
		}
	}
}

func TestThinkingIsLoggedNotStored(t *testing.T) {
	srv := fakeGateway(t, func(last llm.Message, all []llm.Message, hasTools bool) llm.Message {
		if last.Role == "tool" {
			return llm.Message{Content: "<think>second thought</think>Done."}
		}
		return llm.Message{
			Content: "<think>first thought</think>",
			ToolCalls: []llm.ToolCall{{ID: "c1", Type: "function",
				Function: llm.FunctionCall{Name: "list_dir", Arguments: `{}`}}},
		}
	})
	paths, _ := tools.NewPaths(t.TempDir())
	reg := tools.NewRegistry()
	tools.RegisterFS(reg, paths)

	var think strings.Builder
	ag := New(llm.New(srv.URL, "", "main"), reg, "sys", DefaultConfig(), nil)
	ag.Think = &think
	got, err := ag.Run(context.Background(), "go")
	if err != nil {
		t.Fatal(err)
	}
	if got != "Done." {
		t.Fatalf("answer: %q", got)
	}
	if !strings.Contains(think.String(), "first thought") || !strings.Contains(think.String(), "second thought") {
		t.Fatalf("reasoning was not logged: %q", think.String())
	}
	for _, m := range ag.Messages() {
		if strings.Contains(m.Content, "thought") {
			t.Fatalf("reasoning leaked into the history: %+v", m)
		}
	}
}

// rawGateway records every request body and answers with what handle returns.
// Each answer carries usage of 10 prompt and 5 completion tokens.
func rawGateway(t *testing.T, handle func(n int, body map[string]any) map[string]any) (*httptest.Server, *[]map[string]any) {
	t.Helper()
	var requests []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		requests = append(requests, body)
		msg := handle(len(requests)-1, body)
		msg["role"] = "assistant"
		prompt := 10
		if v, ok := msg["_prompt_tokens"].(int); ok { // lets a test report realistic usage
			prompt = v
			delete(msg, "_prompt_tokens")
		}
		json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": msg, "finish_reason": "stop"}},
			"usage":   map[string]any{"prompt_tokens": prompt, "completion_tokens": 5},
		})
	}))
	t.Cleanup(srv.Close)
	return srv, &requests
}

func logRecords(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("log line is not JSON: %q", line)
		}
		out = append(out, rec)
	}
	return out
}

func byMsg(recs []map[string]any, msg string) []map[string]any {
	var out []map[string]any
	for _, r := range recs {
		if r["msg"] == msg {
			out = append(out, r)
		}
	}
	return out
}

func meta(t *testing.T, req map[string]any) map[string]any {
	t.Helper()
	m, ok := req["metadata"].(map[string]any)
	if !ok {
		t.Fatalf("request has no metadata: %v", req)
	}
	return m
}

func TestTracingMetadataAndLogs(t *testing.T) {
	paths, _ := tools.NewPaths(t.TempDir())
	reg := tools.NewRegistry()
	tools.RegisterFS(reg, paths)

	srv, reqs := rawGateway(t, func(n int, body map[string]any) map[string]any {
		msgs := body["messages"].([]any)
		last := msgs[len(msgs)-1].(map[string]any)
		switch {
		case n == 0: // first turn, step 0: call a tool
			return map[string]any{"tool_calls": []any{map[string]any{
				"id": "c1", "type": "function",
				"function": map[string]any{"name": "list_dir", "arguments": "{}"}}}}
		case last["role"] == "tool":
			return map[string]any{"content": "listed"}
		default:
			return map[string]any{"content": "second answer"}
		}
	})

	var logBuf bytes.Buffer
	ag := New(llm.New(srv.URL, "", "main"), reg, "sys", DefaultConfig(), nil)
	ag.Log = slog.New(slog.NewJSONHandler(&logBuf, nil))
	session := ag.SessionID()

	if _, err := ag.Run(context.Background(), "first"); err != nil {
		t.Fatal(err)
	}
	if _, err := ag.Run(context.Background(), "second"); err != nil {
		t.Fatal(err)
	}
	if len(*reqs) != 3 {
		t.Fatalf("expected 3 model calls, got %d", len(*reqs))
	}

	hex32 := regexp.MustCompile(`^[0-9a-f]{32}$`)
	m0, m1, m2 := meta(t, (*reqs)[0]), meta(t, (*reqs)[1]), meta(t, (*reqs)[2])
	if !hex32.MatchString(m0["trace_id"].(string)) {
		t.Fatalf("trace_id must be 32 hex chars: %v", m0["trace_id"])
	}
	if m0["trace_id"] != m1["trace_id"] {
		t.Fatal("both steps of one turn must share a trace id")
	}
	if m0["trace_id"] == m2["trace_id"] {
		t.Fatal("a new user message must start a new trace")
	}
	if m0["session_id"] != session || m2["session_id"] != session {
		t.Fatalf("session id must stay the same within a conversation: %v %v %v", m0["session_id"], m2["session_id"], session)
	}
	if m0["generation_name"] != "step-0" || m1["generation_name"] != "step-1" || m2["generation_name"] != "step-0" {
		t.Fatalf("generation names: %v %v %v", m0["generation_name"], m1["generation_name"], m2["generation_name"])
	}

	recs := logRecords(t, &logBuf)
	if n := len(byMsg(recs, "turn.start")); n != 2 {
		t.Fatalf("turn.start events: %d", n)
	}
	if n := len(byMsg(recs, "llm.call")); n != 3 {
		t.Fatalf("llm.call events: %d", n)
	}
	tc := byMsg(recs, "tool.call")
	if len(tc) != 1 || tc[0]["tool"] != "list_dir" || tc[0]["ok"] != true || tc[0]["trace_id"] != m0["trace_id"] {
		t.Fatalf("tool.call events: %v", tc)
	}
	ends := byMsg(recs, "turn.end")
	if len(ends) != 2 || ends[0]["prompt_tokens"] != float64(20) || ends[0]["steps"] != float64(2) || ends[1]["prompt_tokens"] != float64(10) {
		t.Fatalf("turn.end events: %v", ends)
	}

	if got := ag.Totals(); got != (Totals{Calls: 3, PromptTokens: 30, CompletionTokens: 15}) {
		t.Fatalf("totals: %+v", got)
	}
	ag.Reset()
	if ag.SessionID() == session || ag.Totals() != (Totals{}) {
		t.Fatal("Reset must start a new session with fresh totals")
	}
}

func TestMetadataCanBeDisabled(t *testing.T) {
	srv, reqs := rawGateway(t, func(n int, body map[string]any) map[string]any {
		return map[string]any{"content": "ok"}
	})
	c := llm.New(srv.URL, "", "main")
	c.SendMetadata = false
	ag := New(c, tools.NewRegistry(), "sys", DefaultConfig(), nil)
	if _, err := ag.Run(context.Background(), "hi"); err != nil {
		t.Fatal(err)
	}
	if _, has := (*reqs)[0]["metadata"]; has {
		t.Fatalf("metadata must not be sent: %v", (*reqs)[0])
	}
}

func TestFailuresAreLogged(t *testing.T) {
	srv, _ := rawGateway(t, func(n int, body map[string]any) map[string]any {
		if n == 0 {
			return map[string]any{"tool_calls": []any{map[string]any{
				"id": "c1", "type": "function", "function": map[string]any{"name": "nope", "arguments": "{}"}}}}
		}
		return map[string]any{"content": "done"}
	})
	var logBuf bytes.Buffer
	ag := New(llm.New(srv.URL, "", "main"), tools.NewRegistry(), "sys", DefaultConfig(), nil)
	ag.Log = slog.New(slog.NewJSONHandler(&logBuf, nil))
	if _, err := ag.Run(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	tc := byMsg(logRecords(t, &logBuf), "tool.call")
	if len(tc) != 1 || tc[0]["ok"] != false || tc[0]["level"] != "WARN" {
		t.Fatalf("a failing tool call must be logged as a warning: %v", tc)
	}

	// A gateway failure must produce llm.error and a turn.end with the error.
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusBadGateway)
	}))
	defer bad.Close()
	logBuf.Reset()
	ag2 := New(llm.New(bad.URL, "", "main"), tools.NewRegistry(), "sys", DefaultConfig(), nil)
	ag2.Log = slog.New(slog.NewJSONHandler(&logBuf, nil))
	if _, err := ag2.Run(context.Background(), "go"); err == nil {
		t.Fatal("expected an error")
	}
	recs := logRecords(t, &logBuf)
	ends := byMsg(recs, "turn.end")
	if len(byMsg(recs, "llm.error")) != 1 || len(ends) != 1 || !strings.Contains(ends[0]["error"].(string), "502") {
		t.Fatalf("error events: %v", recs)
	}
}

func TestCompactionIsTracedAndLogged(t *testing.T) {
	srv, reqs := rawGateway(t, func(n int, body map[string]any) map[string]any {
		raw, _ := json.Marshal(body["messages"])
		realistic := len(raw) / 3 // keeps the estimate calibration near 1
		first := body["messages"].([]any)[0].(map[string]any)["content"].(string)
		if strings.Contains(first, "conversation compactor") {
			return map[string]any{"content": "SUMMARY", "_prompt_tokens": realistic}
		}
		return map[string]any{"content": "ok", "_prompt_tokens": realistic}
	})
	var logBuf bytes.Buffer
	cfg := Config{ContextLimit: 400, CompactRatio: 0.5, KeepTurns: 1, MaxSteps: 5}
	ag := New(llm.New(srv.URL, "", "main"), tools.NewRegistry(), "sys", cfg, nil)
	ag.Log = slog.New(slog.NewJSONHandler(&logBuf, nil))
	for i := 0; i < 4; i++ {
		if _, err := ag.Run(context.Background(), strings.Repeat("word ", 60)); err != nil {
			t.Fatal(err)
		}
	}
	found := false
	for _, r := range *reqs {
		if meta(t, r)["generation_name"] == "compaction" {
			found = true
		}
	}
	if !found {
		t.Fatal("the compaction call must be labelled in the trace metadata")
	}
	ev := byMsg(logRecords(t, &logBuf), "compaction")
	if len(ev) == 0 || ev[0]["after_tokens"].(float64) >= ev[0]["before_tokens"].(float64) {
		t.Fatalf("compaction events: %v", ev)
	}
}

func TestRestoreContinuesSavedConversation(t *testing.T) {
	srv, reqs := rawGateway(t, func(n int, body map[string]any) map[string]any {
		return map[string]any{"content": "ok"}
	})
	ag := New(llm.New(srv.URL, "", "main"), tools.NewRegistry(), "NEW SYSTEM", DefaultConfig(), nil)
	saved := []llm.Message{{Role: "user", Content: "earlier question"}, {Role: "assistant", Content: "earlier answer"}}
	ag.Restore("sess-123", saved)
	if ag.SessionID() != "sess-123" {
		t.Fatal(ag.SessionID())
	}
	if _, err := ag.Run(context.Background(), "follow-up"); err != nil {
		t.Fatal(err)
	}
	msgs := (*reqs)[0]["messages"].([]any)
	if len(msgs) != 4 || msgs[0].(map[string]any)["content"] != "NEW SYSTEM" || msgs[1].(map[string]any)["content"] != "earlier question" {
		t.Fatalf("restored history was not sent: %v", msgs)
	}
	if meta(t, (*reqs)[0])["session_id"] != "sess-123" {
		t.Fatal("restored session id must be used in traces")
	}
}
