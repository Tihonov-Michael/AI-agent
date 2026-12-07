package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"assistant/internal/agent"
	"assistant/internal/llm"
	"assistant/internal/tools"
)

type echoRunner struct{}

func (echoRunner) Run(_ context.Context, t Task) (string, error) {
	if t.Input == "fail" {
		return "", io.ErrUnexpectedEOF
	}
	return "echo: " + t.Input, nil
}

func newDispatcher(t *testing.T, r TaskRunner, onDone func(context.Context, Task)) *Dispatcher {
	t.Helper()
	d := &Dispatcher{Repo: &MemRepo{}, Runner: r, Poll: 5 * time.Millisecond, OnDone: onDone}
	ctx, cancel := context.WithCancel(context.Background())
	wait := d.Start(ctx)
	t.Cleanup(func() { cancel(); wait() })
	return d
}

func TestSplitMessage(t *testing.T) {
	long := strings.Repeat("слово ", 1500) // 9000 runes, 2 bytes per letter
	parts := splitMessage(long, 4000)
	if len(parts) < 3 {
		t.Fatalf("%d parts", len(parts))
	}
	var joined []string
	for _, p := range parts {
		if n := len([]rune(p)); n > 4000 || n == 0 {
			t.Fatalf("part of %d runes", n)
		}
		joined = append(joined, strings.Fields(p)...)
	}
	if len(joined) != 1500 {
		t.Fatalf("words lost or duplicated: %d", len(joined))
	}
	if got := splitMessage("short", 4000); len(got) != 1 || got[0] != "short" {
		t.Fatal(got)
	}
	if got := splitMessage(strings.Repeat("я", 9), 4); len(got) != 3 || got[0] != "яяяя" {
		t.Fatalf("no spaces to break at: %v", got)
	}
}

func post(t *testing.T, url, token string, body any) (int, map[string]any) {
	t.Helper()
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", url, bytes.NewReader(b))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func TestHTTPAPI(t *testing.T) {
	d := newDispatcher(t, echoRunner{}, nil)
	srv := httptest.NewServer((&Server{D: d, Token: "s3cret"}).Handler())
	defer srv.Close()

	if code, _ := post(t, srv.URL+"/v1/tasks", "", map[string]any{"input": "x"}); code != 401 {
		t.Fatalf("no token: %d", code)
	}
	if code, _ := post(t, srv.URL+"/v1/tasks", "wrong", map[string]any{"input": "x"}); code != 401 {
		t.Fatalf("wrong token: %d", code)
	}
	code, out := post(t, srv.URL+"/v1/tasks", "s3cret", map[string]any{"conv": "c", "input": "hi", "wait": true})
	if code != 200 || out["status"] != "done" || out["result"] != "echo: hi" {
		t.Fatalf("%d %v", code, out)
	}
	code, out = post(t, srv.URL+"/v1/tasks", "s3cret", map[string]any{"conv": "c", "input": "fail", "wait": true})
	if code != 200 || out["status"] != "failed" || out["error"] == "" {
		t.Fatalf("%d %v", code, out)
	}
	// Without wait: accepted, then fetched by id.
	code, out = post(t, srv.URL+"/v1/tasks", "s3cret", map[string]any{"conv": "c", "input": "later"})
	if code != 202 {
		t.Fatalf("%d %v", code, out)
	}
	id := int64(out["id"].(float64))
	req, _ := http.NewRequest("GET", srv.URL+"/v1/tasks/"+itoa(id)+"?wait=1", nil)
	req.Header.Set("Authorization", "Bearer s3cret")
	resp, _ := http.DefaultClient.Do(req)
	var got map[string]any
	json.NewDecoder(resp.Body).Decode(&got)
	resp.Body.Close()
	if got["result"] != "echo: later" {
		t.Fatalf("%v", got)
	}
	req, _ = http.NewRequest("GET", srv.URL+"/v1/tasks/999", nil)
	req.Header.Set("Authorization", "Bearer s3cret")
	if resp, _ := http.DefaultClient.Do(req); resp.StatusCode != 404 {
		t.Fatalf("unknown task: %d", resp.StatusCode)
	}
	if code, _ := post(t, srv.URL+"/v1/tasks", "s3cret", map[string]any{"conv": "c", "input": ""}); code != 400 {
		t.Fatalf("empty input: %d", code)
	}
	if resp, _ := http.Get(srv.URL + "/healthz"); resp.StatusCode != 200 {
		t.Fatal("healthz must work without a token")
	}
}

func TestHTTPCannotImpersonateTelegram(t *testing.T) {
	var mu sync.Mutex
	var sources []string
	d := newDispatcher(t, echoRunner{}, func(_ context.Context, tk Task) {
		mu.Lock()
		sources = append(sources, tk.Source+"/"+tk.ReplyTo)
		mu.Unlock()
	})
	srv := httptest.NewServer((&Server{D: d}).Handler())
	defer srv.Close()
	post(t, srv.URL+"/v1/tasks", "", map[string]any{"conv": "c", "input": "x", "source": "telegram", "wait": true})
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if len(sources) != 1 || sources[0] != "http/" {
		t.Fatalf("source must be forced to http: %v", sources)
	}
}

func TestClientAsk(t *testing.T) {
	d := newDispatcher(t, echoRunner{}, nil)
	srv := httptest.NewServer((&Server{D: d, Token: "tok"}).Handler())
	defer srv.Close()
	got, err := NewClient(srv.URL, "tok").Ask(context.Background(), "cli", "ping")
	if err != nil || got != "echo: ping" {
		t.Fatalf("%q %v", got, err)
	}
	if _, err := NewClient(srv.URL, "bad").Ask(context.Background(), "cli", "ping"); err == nil || !strings.Contains(err.Error(), "token") {
		t.Fatalf("%v", err)
	}
	if _, err := NewClient(srv.URL, "tok").Ask(context.Background(), "cli", "fail"); err == nil {
		t.Fatal("a failed task must be an error")
	}
	if _, err := NewClient("http://127.0.0.1:1", "").Ask(context.Background(), "cli", "x"); err == nil || !strings.Contains(err.Error(), "not reachable") {
		t.Fatalf("%v", err)
	}
}

// fakeTelegram serves getUpdates (the first call returns the queued updates,
// later calls wait) and records the other methods.
type fakeTelegram struct {
	mu      sync.Mutex
	updates []map[string]any
	sent    []map[string]any
	offsets []float64
	actions int
}

func (f *fakeTelegram) handler(token string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method := strings.TrimPrefix(r.URL.Path, "/bot"+token+"/")
		var p map[string]any
		json.NewDecoder(r.Body).Decode(&p)
		f.mu.Lock()
		result := any([]any{})
		switch method {
		case "getUpdates":
			f.offsets = append(f.offsets, p["offset"].(float64))
			if len(f.updates) > 0 {
				result, f.updates = f.updates, nil
			} else {
				f.mu.Unlock()
				time.Sleep(20 * time.Millisecond)
				f.mu.Lock()
			}
		case "sendMessage":
			f.sent = append(f.sent, p)
			result = map[string]any{}
		case "sendChatAction":
			f.actions++
			result = true
		}
		f.mu.Unlock()
		json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": result})
	})
}

func msg(id int, chat int64, typ, text string) map[string]any {
	return map[string]any{"update_id": id, "message": map[string]any{
		"from": map[string]any{"id": chat}, "chat": map[string]any{"id": chat, "type": typ}, "text": text}}
}

func TestTelegramBot(t *testing.T) {
	const token = "123:SECRET"
	f := &fakeTelegram{updates: []map[string]any{
		msg(10, 42, "private", "привет"),
		msg(11, 99, "private", "hack me"),
		msg(12, 42, "private", "/help"),
		msg(13, -5, "group", "hello group"),
		{"update_id": 14}, // not a message
	}}
	api := httptest.NewServer(f.handler(token))
	defer api.Close()

	bot := &Telegram{Token: token, BaseURL: api.URL, Allowed: map[int64]bool{42: true, -5: true}, PollTimeout: 1}
	d := newDispatcher(t, echoRunner{}, bot.Deliver)
	bot.D = d
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { bot.Run(ctx); close(done) }()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		f.mu.Lock()
		n := len(f.sent)
		f.mu.Unlock()
		if n >= 4 && len(f.offsets) >= 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done

	f.mu.Lock()
	defer f.mu.Unlock()
	byChat := map[int64][]string{}
	for _, s := range f.sent {
		c := int64(s["chat_id"].(float64))
		byChat[c] = append(byChat[c], s["text"].(string))
	}
	if !contains(byChat[42], "echo: привет") || !contains(byChat[42], helpText) {
		t.Fatalf("allowed chat: %v", byChat[42])
	}
	if len(byChat[99]) != 1 || !strings.Contains(byChat[99][0], "Нет доступа") || !strings.Contains(byChat[99][0], "99") {
		t.Fatalf("stranger must be refused and told the chat id: %v", byChat[99])
	}
	if len(byChat[-5]) != 1 || !strings.Contains(byChat[-5][0], "Нет доступа") {
		t.Fatalf("group chats must be refused even if listed: %v", byChat[-5])
	}
	if f.offsets[0] != 0 || f.offsets[1] != 15 {
		t.Fatalf("offsets must confirm handled updates: %v", f.offsets)
	}
	if f.actions == 0 {
		t.Fatal("typing indicator was not sent")
	}
}

func TestTelegramNewCommandAndErrors(t *testing.T) {
	const token = "1:T"
	f := &fakeTelegram{updates: []map[string]any{msg(1, 7, "private", "/new@my_bot"), msg(2, 7, "private", "fail")}}
	api := httptest.NewServer(f.handler(token))
	defer api.Close()
	var mu sync.Mutex
	var inputs []string
	bot := &Telegram{Token: token, BaseURL: api.URL, Allowed: map[int64]bool{7: true}, PollTimeout: 1}
	d := newDispatcher(t, runnerFn(func(ctx context.Context, tk Task) (string, error) {
		mu.Lock()
		inputs = append(inputs, tk.Input)
		mu.Unlock()
		return echoRunner{}.Run(ctx, tk)
	}), bot.Deliver)
	bot.D = d
	ctx, cancel := context.WithCancel(context.Background())
	go bot.Run(ctx)
	defer cancel()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		f.mu.Lock()
		n := len(f.sent)
		f.mu.Unlock()
		if n >= 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(inputs) != 2 || inputs[0] != resetCommand {
		t.Fatalf("/new@bot must become the reset command: %v", inputs)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var texts []string
	for _, s := range f.sent {
		texts = append(texts, s["text"].(string))
	}
	if !containsPrefix(texts, "Ошибка:") {
		t.Fatalf("a failed task must be reported to the user: %v", texts)
	}
}

func TestTelegramErrorsDoNotLeakToken(t *testing.T) {
	bot := &Telegram{Token: "123:SECRET", BaseURL: "http://127.0.0.1:1"}
	err := bot.call(context.Background(), "getMe", map[string]any{}, nil)
	if err == nil || strings.Contains(err.Error(), "SECRET") {
		t.Fatalf("token leaked or no error: %v", err)
	}
}

type runnerFn func(context.Context, Task) (string, error)

func (f runnerFn) Run(ctx context.Context, t Task) (string, error) { return f(ctx, t) }

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
func containsPrefix(list []string, p string) bool {
	for _, x := range list {
		if strings.HasPrefix(x, p) {
			return true
		}
	}
	return false
}
func itoa(i int64) string { b, _ := json.Marshal(i); return string(b) }

// --- Runner -----------------------------------------------------------------

type memSessions struct {
	mu       sync.Mutex
	sessions map[string][]llm.Message
	conv     map[string]string
}

func newSessions() *memSessions {
	return &memSessions{sessions: map[string][]llm.Message{}, conv: map[string]string{}}
}
func (m *memSessions) SaveSession(_ context.Context, id string, msgs []llm.Message) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sessions[id] = append([]llm.Message(nil), msgs[1:]...)
	return nil
}
func (m *memSessions) LoadSession(_ context.Context, id string) ([]llm.Message, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	msgs, ok := m.sessions[id]
	return msgs, ok, nil
}
func (m *memSessions) ConvSession(_ context.Context, c string) (string, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	id, ok := m.conv[c]
	return id, ok, nil
}
func (m *memSessions) SetConvSession(_ context.Context, c, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.conv[c] = id
	return nil
}

func gateway(t *testing.T, seen *[]int) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []map[string]any `json:"messages"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		*seen = append(*seen, len(body.Messages))
		json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{
			"message": map[string]any{"role": "assistant", "content": "answer"}, "finish_reason": "stop"}}})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newRunner(srv *httptest.Server, st SessionStore) *Runner {
	return &Runner{
		NewAgent: func() *agent.Agent {
			return agent.New(llm.New(srv.URL, "", "main"), tools.NewRegistry(), "sys", agent.DefaultConfig(), nil)
		},
		System: func() string { return "fresh system" },
		Store:  st,
	}
}

func TestRunnerKeepsSeparateHistoriesPerConversation(t *testing.T) {
	var seen []int
	r := newRunner(gateway(t, &seen), nil)
	ctx := context.Background()
	for _, c := range []string{"a", "a", "b"} {
		if out, err := r.Run(ctx, Task{Conv: c, Input: "hi"}); err != nil || out != "answer" {
			t.Fatalf("%q %v", out, err)
		}
	}
	// system+user | system+user+assistant+user | system+user again for "b"
	if len(seen) != 3 || seen[0] != 2 || seen[1] != 4 || seen[2] != 2 {
		t.Fatalf("history sizes sent to the model: %v", seen)
	}
}

func TestRunnerResetAndPersistence(t *testing.T) {
	var seen []int
	srv := gateway(t, &seen)
	st := newSessions()
	ctx := context.Background()

	r1 := newRunner(srv, st)
	r1.Run(ctx, Task{Conv: "tg:1", Input: "one"})
	sid1 := st.conv["tg:1"]
	if sid1 == "" || len(st.sessions[sid1]) != 2 {
		t.Fatalf("session not saved: %q %v", sid1, st.sessions)
	}

	// A new process (new Runner) continues the same conversation.
	r2 := newRunner(srv, st)
	r2.Run(ctx, Task{Conv: "tg:1", Input: "two"})
	if seen[len(seen)-1] != 4 {
		t.Fatalf("restored history was not sent: %v", seen)
	}

	out, err := r2.Run(ctx, Task{Conv: "tg:1", Input: " /new "})
	if err != nil || !strings.Contains(out, "новый диалог") {
		t.Fatalf("%q %v", out, err)
	}
	if st.conv["tg:1"] == sid1 {
		t.Fatal("/new must switch the conversation to a new session")
	}
	r2.Run(ctx, Task{Conv: "tg:1", Input: "three"})
	if seen[len(seen)-1] != 2 {
		t.Fatalf("history must start from scratch after /new: %v", seen)
	}
	if len(st.sessions[sid1]) != 4 {
		t.Fatal("the old session must stay saved")
	}
}

func TestRunnerReportsModelErrors(t *testing.T) {
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "down", 502) }))
	defer bad.Close()
	r := newRunner(bad, newSessions())
	if _, err := r.Run(context.Background(), Task{Conv: "c", Input: "x"}); err == nil || !strings.Contains(err.Error(), "502") {
		t.Fatalf("%v", err)
	}
}

// A tool must be able to tell which conversation called it (reminders use it).
func TestRunnerPassesConversationToTools(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []map[string]any `json:"messages"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		msg := map[string]any{"role": "assistant", "content": "done"}
		if last := body.Messages[len(body.Messages)-1]; last["role"] == "user" {
			msg = map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{
				"id": "c1", "type": "function", "function": map[string]any{"name": "whoami", "arguments": "{}"}}}}
		}
		json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": msg, "finish_reason": "stop"}}})
	}))
	defer srv.Close()

	var seen string
	reg := tools.NewRegistry()
	reg.Register("whoami", "x", `{"type":"object"}`, func(ctx context.Context, _ json.RawMessage) (string, error) {
		seen = tools.ConvFrom(ctx)
		return "ok", nil
	})
	r := &Runner{NewAgent: func() *agent.Agent {
		return agent.New(llm.New(srv.URL, "", "main"), reg, "sys", agent.DefaultConfig(), nil)
	}}
	if _, err := r.Run(context.Background(), Task{Conv: "telegram:42", Input: "who?"}); err != nil {
		t.Fatal(err)
	}
	if seen != "telegram:42" {
		t.Fatalf("tool saw conversation %q", seen)
	}
	if tools.ConvFrom(context.Background()) != "cli" {
		t.Fatal("the default conversation is cli")
	}
}

func TestTelegramSendTextReturnsErrorsAndDefaultChat(t *testing.T) {
	bot := &Telegram{Token: "1:T", BaseURL: "http://127.0.0.1:1", Allowed: map[int64]bool{900: true, 77: true, -5: true}}
	if bot.DefaultChat() != 77 {
		t.Fatalf("default chat: %d", bot.DefaultChat())
	}
	if (&Telegram{Allowed: map[int64]bool{-5: true}}).DefaultChat() != 0 {
		t.Fatal("groups are never a default chat")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // do not wait for the retries
	if err := bot.SendText(ctx, 77, "hi"); err == nil {
		t.Fatal("a failed delivery must be reported to the caller (the scheduler retries it)")
	}

	const token = "1:T"
	f := &fakeTelegram{}
	api := httptest.NewServer(f.handler(token))
	defer api.Close()
	ok := &Telegram{Token: token, BaseURL: api.URL}
	if err := ok.SendText(context.Background(), 5, strings.Repeat("a ", 3000)); err != nil {
		t.Fatal(err)
	}
	if len(f.sent) != 2 {
		t.Fatalf("a 6000 character text must be sent as 2 messages, got %d", len(f.sent))
	}
}
