package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Telegram is a bot that long-polls the Bot API (no public address needed) and
// puts every message of an allowed chat into the task queue. The answer is
// sent by Deliver when the task has finished.
type Telegram struct {
	Token   string
	Allowed map[int64]bool // chat ids that may talk to the assistant
	BaseURL string         // default https://api.telegram.org
	HTTP    *http.Client
	D       *Dispatcher
	Log     *slog.Logger
	// PollTimeout is the long-poll time in seconds (default 30).
	PollTimeout int
}

const telegramLimit = 4000 // the API allows 4096 characters per message

const helpText = "Я личный ассистент. Просто напиши задачу.\n/new — начать новый диалог (память о тебе сохраняется)\n/help — эта справка"

func (b *Telegram) base() string {
	if b.BaseURL != "" {
		return strings.TrimRight(b.BaseURL, "/")
	}
	return "https://api.telegram.org"
}

func (b *Telegram) client() *http.Client {
	if b.HTTP != nil {
		return b.HTTP
	}
	return &http.Client{Timeout: 70 * time.Second}
}

func (b *Telegram) log() *slog.Logger {
	if b.Log != nil {
		return b.Log
	}
	return slog.New(slog.DiscardHandler)
}

// call invokes a Bot API method. Errors never contain the token (it is part
// of the URL, and net/http includes the URL in its errors).
func (b *Telegram) call(ctx context.Context, method string, params, out any) error {
	body, err := json.Marshal(params)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.base()+"/bot"+b.Token+"/"+method, bytes.NewReader(body))
	if err != nil {
		return b.redact(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.client().Do(req)
	if err != nil {
		return b.redact(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	var env struct {
		OK          bool            `json:"ok"`
		Description string          `json:"description"`
		Result      json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(data, &env); err != nil {
		return fmt.Errorf("telegram %s: HTTP %d, not JSON", method, resp.StatusCode)
	}
	if !env.OK {
		return fmt.Errorf("telegram %s: %s (HTTP %d)", method, env.Description, resp.StatusCode)
	}
	if out != nil {
		return json.Unmarshal(env.Result, out)
	}
	return nil
}

func (b *Telegram) redact(err error) error {
	return errors.New(strings.ReplaceAll(err.Error(), b.Token, "<token>"))
}

type update struct {
	UpdateID int64 `json:"update_id"`
	Message  *struct {
		From *struct {
			ID int64 `json:"id"`
		} `json:"from"`
		Chat struct {
			ID   int64  `json:"id"`
			Type string `json:"type"`
		} `json:"chat"`
		Text string `json:"text"`
	} `json:"message"`
}

// Run polls until ctx ends.
func (b *Telegram) Run(ctx context.Context) {
	timeout := b.PollTimeout
	if timeout <= 0 {
		timeout = 30
	}
	var offset int64
	backoff := time.Second
	b.log().Info("telegram.start", "allowed_chats", len(b.Allowed))
	for ctx.Err() == nil {
		var updates []update
		err := b.call(ctx, "getUpdates", map[string]any{
			"offset": offset, "timeout": timeout, "allowed_updates": []string{"message"},
		}, &updates)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			b.log().Warn("telegram.poll", "error", err.Error(), "retry_in", backoff.String())
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			backoff = min(backoff*2, 30*time.Second)
			continue
		}
		backoff = time.Second
		for _, u := range updates {
			offset = u.UpdateID + 1
			b.handle(ctx, u)
		}
	}
}

func (b *Telegram) handle(ctx context.Context, u update) {
	m := u.Message
	if m == nil || strings.TrimSpace(m.Text) == "" {
		return
	}
	chat := m.Chat.ID
	// Only private chats of allowed users: a group would share one conversation
	// (and the assistant's shell) with everyone in it.
	if m.Chat.Type != "private" || !b.Allowed[chat] {
		b.log().Warn("telegram.denied", "chat_id", chat, "chat_type", m.Chat.Type)
		b.send(ctx, chat, fmt.Sprintf("Нет доступа. Id этого чата: %d. Владелец может добавить его в TELEGRAM_ALLOWED_CHATS.", chat))
		return
	}
	text := strings.TrimSpace(m.Text)
	switch cmd, _, _ := strings.Cut(text, " "); strings.Split(cmd, "@")[0] {
	case "/start", "/help":
		b.send(ctx, chat, helpText)
		return
	case "/new":
		text = resetCommand
	}
	id, err := b.D.Submit(ctx, Task{
		Conv: "telegram:" + strconv.FormatInt(chat, 10), Source: "telegram",
		ReplyTo: strconv.FormatInt(chat, 10), Input: text,
	})
	if err != nil {
		b.log().Error("telegram.submit", "error", err.Error())
		b.send(ctx, chat, "Не смог поставить задачу в очередь: "+err.Error())
		return
	}
	go b.typing(ctx, chat, id)
}

// typing shows "typing..." while the task is being worked on.
func (b *Telegram) typing(ctx context.Context, chat, id int64) {
	tick := time.NewTicker(4 * time.Second)
	defer tick.Stop()
	for {
		_ = b.call(ctx, "sendChatAction", map[string]any{"chat_id": chat, "action": "typing"}, nil)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		if t, err := b.D.Repo.Get(ctx, id); err != nil || t == nil || t.IsFinished() {
			return
		}
	}
}

// Deliver sends the result of a finished Telegram task to its chat. Use it as
// (part of) the dispatcher's OnDone.
func (b *Telegram) Deliver(ctx context.Context, t Task) {
	if t.Source != "telegram" {
		return
	}
	chat, err := strconv.ParseInt(t.ReplyTo, 10, 64)
	if err != nil {
		return
	}
	text := t.Result
	if t.Status == Failed {
		text = "Ошибка: " + t.Error
	}
	if strings.TrimSpace(text) == "" {
		text = "(пустой ответ)"
	}
	b.send(ctx, chat, text)
}

// send delivers a message and logs a failure.
func (b *Telegram) send(ctx context.Context, chat int64, text string) {
	if err := b.SendText(ctx, chat, text); err != nil {
		b.log().Error("telegram.send", "chat_id", chat, "error", err.Error())
	}
}

// SendText splits long texts and retries a few times; it returns the last error.
func (b *Telegram) SendText(ctx context.Context, chat int64, text string) error {
	for _, part := range splitMessage(text, telegramLimit) {
		var err error
		for attempt := 0; attempt < 3; attempt++ {
			if err = b.call(ctx, "sendMessage", map[string]any{"chat_id": chat, "text": part}, nil); err == nil {
				break
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(attempt+1) * time.Second):
			}
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// DefaultChat is the chat for messages that belong to no Telegram
// conversation (reminders created from the CLI): the lowest allowed chat id,
// 0 if there is none.
func (b *Telegram) DefaultChat() int64 {
	var best int64
	for id := range b.Allowed {
		if id > 0 && (best == 0 || id < best) {
			best = id
		}
	}
	return best
}

// splitMessage cuts text into pieces of at most max runes, preferring to
// break at a newline or a space.
func splitMessage(s string, max int) []string {
	var parts []string
	for utf8.RuneCountInString(s) > max {
		cut, n := len(s), 0
		for i := range s { // byte offset of the max-th rune
			if n == max {
				cut = i
				break
			}
			n++
		}
		head := s[:cut]
		if i := strings.LastIndexAny(head, "\n "); i > cut/2 {
			cut = i + 1
			head = s[:cut]
		}
		parts = append(parts, strings.TrimRight(head, " \n"))
		s = s[cut:]
	}
	if strings.TrimSpace(s) != "" || len(parts) == 0 {
		parts = append(parts, s)
	}
	return parts
}
