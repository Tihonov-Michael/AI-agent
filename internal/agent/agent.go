// Package agent is the core loop: send messages to the model, execute the
// tool calls it asks for, feed the results back, repeat until it answers.
package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"assistant/internal/llm"
	"assistant/internal/obs"
	"assistant/internal/tools"
)

type Config struct {
	ContextLimit int     // context window of the model, in tokens
	CompactRatio float64 // compact when estimated usage exceeds this share of the limit
	KeepTurns    int     // user turns kept verbatim after compaction
	MaxSteps     int     // max model calls per user message
}

func DefaultConfig() Config {
	return Config{ContextLimit: 32768, CompactRatio: 0.75, KeepTurns: 2, MaxSteps: 30}
}

// Totals are the token counts reported by the gateway for the current
// conversation (all model calls, including compaction).
type Totals struct {
	Calls            int
	PromptTokens     int
	CompletionTokens int
}

type Agent struct {
	LLM   *llm.Client
	Tools *tools.Registry
	Cfg   Config
	Out   io.Writer // progress output (tool calls, compaction notices)
	// Think receives the model's reasoning (separate field or <think> blocks).
	// nil = discard. Reasoning is never stored in the history.
	Think io.Writer
	// Log receives structured events (turns, model calls, tool calls,
	// compaction). Never nil.
	Log *slog.Logger

	system     string
	msgs       []llm.Message
	toolTokens int
	calib      float64 // real prompt tokens / our estimate, learned from usage

	sessionID string // one per conversation, changes on Reset
	trace     string // one per user message, set while Run is active
	totals    Totals
}

func New(c *llm.Client, reg *tools.Registry, system string, cfg Config, out io.Writer) *Agent {
	if out == nil {
		out = io.Discard
	}
	a := &Agent{LLM: c, Tools: reg, Cfg: cfg, Out: out, Log: obs.Discard(), system: system, calib: 1}
	if b, err := json.Marshal(reg.Defs()); err == nil {
		a.toolTokens = len(b) / 3
	}
	a.Reset()
	return a
}

// Reset starts a new conversation (and a new session id).
func (a *Agent) Reset() {
	a.msgs = []llm.Message{{Role: "system", Content: a.system}}
	a.sessionID = obs.NewID(8)
	a.totals = Totals{}
}

// SetSystem updates the system prompt without resetting the conversation.
func (a *Agent) SetSystem(system string) {
	a.system = system
	a.msgs[0].Content = system
}

// Restore continues a saved conversation: msgs is the history without the
// system message (which is always the current one).
func (a *Agent) Restore(sessionID string, msgs []llm.Message) {
	a.msgs = append([]llm.Message{{Role: "system", Content: a.system}}, msgs...)
	if sessionID != "" {
		a.sessionID = sessionID
	}
	a.totals = Totals{}
}

// Messages returns a copy of the current history.
func (a *Agent) Messages() []llm.Message {
	return append([]llm.Message(nil), a.msgs...)
}

// Stats returns the estimated context usage and the limit, in tokens.
func (a *Agent) Stats() (used, limit int) {
	return a.used(), a.Cfg.ContextLimit
}

// SessionID identifies the current conversation in logs and traces.
func (a *Agent) SessionID() string { return a.sessionID }

// Totals returns the token usage reported by the gateway in this conversation.
func (a *Agent) Totals() Totals { return a.totals }

func (a *Agent) addUsage(u llm.Usage) {
	a.totals.Calls++
	a.totals.PromptTokens += u.PromptTokens
	a.totals.CompletionTokens += u.CompletionTokens
}

// meta is the tracing metadata sent to the gateway with a model call.
func (a *Agent) meta(generation string) map[string]any {
	trace := a.trace
	if trace == "" { // a call outside Run, e.g. the /compact command
		trace = obs.NewID(16)
	}
	return map[string]any{
		"trace_id":        trace,
		"session_id":      a.sessionID,
		"trace_name":      "assistant-turn",
		"generation_name": generation,
		"tags":            []string{"assistant"},
	}
}

func ms(d time.Duration) int64 { return d.Milliseconds() }

// Run handles one user message and returns the final answer.
func (a *Agent) Run(ctx context.Context, input string) (answer string, err error) {
	a.trace = obs.NewID(16)
	started := time.Now()
	before := a.totals
	steps := 0
	a.Log.Info("turn.start", "session_id", a.sessionID, "trace_id", a.trace, "input_chars", len(input))
	defer func() {
		attrs := []any{
			"session_id", a.sessionID, "trace_id", a.trace,
			"duration_ms", ms(time.Since(started)), "steps", steps,
			"prompt_tokens", a.totals.PromptTokens - before.PromptTokens,
			"completion_tokens", a.totals.CompletionTokens - before.CompletionTokens,
			"answer_chars", len(answer),
		}
		if err != nil {
			a.Log.Warn("turn.end", append(attrs, "error", err.Error())...)
		} else {
			a.Log.Info("turn.end", attrs...)
		}
		a.trace = ""
	}()

	a.msgs = append(a.msgs, llm.Message{Role: "user", Content: input})

	for step := 0; step < a.Cfg.MaxSteps; step++ {
		if cerr := a.maybeCompact(ctx); cerr != nil {
			fmt.Fprintf(a.Out, "  ! compaction failed: %v\n", cerr)
		}

		est := a.rawEstimate()
		callCtx := llm.WithMetadata(ctx, a.meta(fmt.Sprintf("step-%d", step)))
		t0 := time.Now()
		resp, cerr := a.LLM.Chat(callCtx, a.msgs, a.Tools.Defs())
		if cerr != nil {
			a.Log.Error("llm.error", "session_id", a.sessionID, "trace_id", a.trace, "step", step,
				"duration_ms", ms(time.Since(t0)), "error", cerr.Error())
			return "", cerr
		}
		steps++
		a.addUsage(resp.Usage)
		a.calibrate(est, resp.Usage.PromptTokens)

		choice := resp.Choices[0]
		msg := choice.Message
		msg.Role = "assistant"
		content, thinking := splitThink(msg.Content)
		msg.Content = content
		if choice.Thinking != "" {
			thinking = strings.TrimSpace(choice.Thinking + "\n" + thinking)
		}
		if thinking != "" && a.Think != nil {
			fmt.Fprintf(a.Think, "[thinking, step %d]\n%s\n\n", step, thinking)
		}
		for i := range msg.ToolCalls {
			if msg.ToolCalls[i].ID == "" {
				msg.ToolCalls[i].ID = fmt.Sprintf("call_%d_%d", step, i)
			}
			msg.ToolCalls[i].Type = "function"
		}
		a.msgs = append(a.msgs, msg)
		a.Log.Info("llm.call", "session_id", a.sessionID, "trace_id", a.trace, "step", step,
			"duration_ms", ms(time.Since(t0)),
			"prompt_tokens", resp.Usage.PromptTokens, "completion_tokens", resp.Usage.CompletionTokens,
			"finish_reason", choice.FinishReason, "tool_calls", len(msg.ToolCalls),
			"thinking_chars", len(thinking), "context_estimate", a.used())

		if len(msg.ToolCalls) == 0 {
			return msg.Content, nil
		}
		// Every tool call must get a result, even after cancellation, or the
		// history becomes invalid for the next request.
		for _, tc := range msg.ToolCalls {
			fmt.Fprintf(a.Out, "  > %s %s\n", tc.Function.Name, short(tc.Function.Arguments, 120))
			t1 := time.Now()
			result, ok := a.Tools.Run(ctx, tc.Function.Name, tc.Function.Arguments)
			level := slog.LevelInfo
			if !ok {
				level = slog.LevelWarn
			}
			a.Log.Log(ctx, level, "tool.call", "session_id", a.sessionID, "trace_id", a.trace, "step", step,
				"tool", tc.Function.Name, "ok", ok, "duration_ms", ms(time.Since(t1)),
				"args", short(tc.Function.Arguments, 200), "result_chars", len(result))
			a.msgs = append(a.msgs, llm.Message{Role: "tool", ToolCallID: tc.ID, Content: result})
		}
	}
	return "", fmt.Errorf("stopped after %d steps without a final answer", a.Cfg.MaxSteps)
}

var thinkRe = regexp.MustCompile(`(?s)<think>.*?</think>`)

// splitThink separates reasoning from the answer in message content. It
// handles a complete <think>...</think> block, a lone closing tag (when the
// chat template already opened the block) and an unclosed block (when the
// output was cut off).
func splitThink(s string) (answer, thinking string) {
	var parts []string
	s = thinkRe.ReplaceAllStringFunc(s, func(m string) string {
		m = strings.TrimSuffix(strings.TrimPrefix(m, "<think>"), "</think>")
		parts = append(parts, strings.TrimSpace(m))
		return ""
	})
	if i := strings.LastIndex(s, "</think>"); i >= 0 {
		parts = append(parts, strings.TrimSpace(s[:i]))
		s = s[i+len("</think>"):]
	}
	if i := strings.Index(s, "<think>"); i >= 0 {
		parts = append(parts, strings.TrimSpace(s[i+len("<think>"):]))
		s = s[:i]
	}
	var kept []string
	for _, p := range parts {
		if p != "" {
			kept = append(kept, p)
		}
	}
	return strings.TrimSpace(s), strings.Join(kept, "\n")
}

func stripThink(s string) string {
	answer, _ := splitThink(s)
	return answer
}

func short(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > n {
		s = strings.ToValidUTF8(s[:n], "") + "..."
	}
	return s
}

const compactorPrompt = `You are a conversation compactor for an AI assistant. You receive a transcript of an earlier part of a conversation between a user and the assistant (including tool calls and results). Write a compact summary that lets the assistant continue the work without the transcript.

Keep: the user's goals and preferences, decisions made, facts learned, exact file paths, names, commands and values that may be needed again, what has been done, and what is still open.
Drop: pleasantries, raw tool output, dead ends.
Write plain text, no more than 400 words, in the language of the conversation.`

// rawEstimate is a rough token estimate: bytes/3 is deliberately pessimistic
// for English and about right for Russian (2 bytes per Cyrillic letter).
func (a *Agent) rawEstimate() int {
	n := a.toolTokens
	for _, m := range a.msgs {
		n += estimateMessage(m)
	}
	return n
}

func estimateMessage(m llm.Message) int {
	n := len(m.Content)
	for _, tc := range m.ToolCalls {
		n += len(tc.Function.Name) + len(tc.Function.Arguments)
	}
	return n/3 + 4
}

// used is the estimate corrected by the ratio learned from real usage numbers.
func (a *Agent) used() int {
	return int(float64(a.rawEstimate()) * a.calib)
}

// calibrate compares our estimate with the prompt token count reported by the
// gateway and smooths the correction factor.
func (a *Agent) calibrate(est, promptTokens int) {
	if est <= 0 || promptTokens <= 0 {
		return
	}
	r := float64(promptTokens) / float64(est)
	r = max(0.3, min(r, 3))
	a.calib = 0.5*a.calib + 0.5*r
}

func (a *Agent) maybeCompact(ctx context.Context) error {
	threshold := int(float64(a.Cfg.ContextLimit) * a.Cfg.CompactRatio)
	if a.used() <= threshold {
		return nil
	}
	done, err := a.Compact(ctx)
	if err != nil {
		return err
	}
	if a.used() > threshold && a.prune() {
		done = true
	}
	if done {
		fmt.Fprintf(a.Out, "  ~ context compacted (~%d/%d tokens)\n", a.used(), a.Cfg.ContextLimit)
	}
	return nil
}

// Compact replaces the older part of the history by a model-written summary.
// The summary is merged into the first kept user message, so the history keeps
// the usual system -> user -> assistant shape. Returns false if there was
// nothing to compact.
func (a *Agent) Compact(ctx context.Context) (bool, error) {
	cut := a.cutIndex()
	if cut <= 1 {
		return false, nil
	}
	old := a.msgs[1:cut]
	req := []llm.Message{
		{Role: "system", Content: compactorPrompt},
		{Role: "user", Content: renderTranscript(old)},
	}
	t0, before := time.Now(), a.used()
	resp, err := a.LLM.Chat(llm.WithMetadata(ctx, a.meta("compaction")), req, nil)
	if err != nil {
		a.Log.Error("compaction.error", "session_id", a.sessionID, "trace_id", a.trace,
			"duration_ms", ms(time.Since(t0)), "error", err.Error())
		return false, err
	}
	a.addUsage(resp.Usage)
	summary := stripThink(resp.Choices[0].Message.Content)
	if summary == "" {
		return false, fmt.Errorf("the model returned an empty summary")
	}
	kept := append([]llm.Message(nil), a.msgs[cut:]...)
	kept[0].Content = "[Summary of the earlier conversation]\n" + summary + "\n[End of summary]\n\n" + kept[0].Content
	a.msgs = append([]llm.Message{a.msgs[0]}, kept...)
	a.Log.Info("compaction", "session_id", a.sessionID, "trace_id", a.trace,
		"summarized_messages", len(old), "before_tokens", before, "after_tokens", a.used(),
		"summary_chars", len(summary), "duration_ms", ms(time.Since(t0)))
	return true, nil
}

// cutIndex returns the index of the first message to keep: a user message, so
// that no assistant tool_calls is separated from its tool results. 0 means
// there is nothing that can be cut.
func (a *Agent) cutIndex() int {
	var users []int
	for i := 1; i < len(a.msgs); i++ {
		if a.msgs[i].Role == "user" {
			users = append(users, i)
		}
	}
	if len(users) < 2 {
		return 0
	}
	keep := max(a.Cfg.KeepTurns, 1)
	if len(users) <= keep {
		keep = len(users) - 1
	}
	return users[len(users)-keep]
}

// prune shortens old tool results when compaction alone is not enough (for
// example, one very long task). The last few messages stay intact.
func (a *Agent) prune() bool {
	changed := false
	for i := 1; i < len(a.msgs)-4; i++ {
		m := &a.msgs[i]
		if m.Role == "tool" && len(m.Content) > 1000 {
			m.Content = strings.ToValidUTF8(m.Content[:500], "") + "\n...[old tool output pruned]"
			changed = true
		}
	}
	return changed
}

func renderTranscript(msgs []llm.Message) string {
	var b strings.Builder
	for _, m := range msgs {
		switch m.Role {
		case "user":
			fmt.Fprintf(&b, "USER: %s\n\n", clip(m.Content, 8000))
		case "assistant":
			if m.Content != "" {
				fmt.Fprintf(&b, "ASSISTANT: %s\n", clip(m.Content, 3000))
			}
			for _, tc := range m.ToolCalls {
				fmt.Fprintf(&b, "ASSISTANT CALLED %s(%s)\n", tc.Function.Name, clip(tc.Function.Arguments, 300))
			}
			b.WriteString("\n")
		case "tool":
			fmt.Fprintf(&b, "TOOL RESULT: %s\n\n", clip(m.Content, 1200))
		}
	}
	return b.String()
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "") + "...[clipped]"
}
