// Package daemon runs conversations submitted through the HTTP API or Telegram.
package daemon

import (
	"context"
	"strings"
	"sync"

	"assistant/internal/agent"
	"assistant/internal/llm"
	"assistant/internal/tools"
)

// SessionStore persists conversations (memory.Store implements it).
type SessionStore interface {
	SaveSession(ctx context.Context, id string, msgs []llm.Message) error
	LoadSession(ctx context.Context, id string) ([]llm.Message, bool, error)
	ConvSession(ctx context.Context, conv string) (string, bool, error)
	SetConvSession(ctx context.Context, conv, sessionID string) error
}

// Runner keeps one agent (one history) per conversation key and runs tasks on
// it. The task queue guarantees that one conversation is never run twice at the
// same time, so the agents themselves need no locking.
type Runner struct {
	NewAgent func() *agent.Agent
	System   func() string // fresh system prompt (it contains the date)
	Store    SessionStore  // nil: histories live only in memory

	mu     sync.Mutex
	agents map[string]*agent.Agent
}

const resetCommand = "/new"

func (r *Runner) agentFor(ctx context.Context, conv string) (*agent.Agent, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if ag, ok := r.agents[conv]; ok {
		return ag, nil
	}
	if r.agents == nil {
		r.agents = map[string]*agent.Agent{}
	}
	ag := r.NewAgent()
	if r.Store != nil {
		if sid, ok, err := r.Store.ConvSession(ctx, conv); err != nil {
			return nil, err
		} else if ok {
			if msgs, found, err := r.Store.LoadSession(ctx, sid); err != nil {
				return nil, err
			} else if found {
				ag.Restore(sid, msgs)
			} else {
				ag.Restore(sid, nil)
			}
		} else if err := r.Store.SetConvSession(ctx, conv, ag.SessionID()); err != nil {
			return nil, err
		}
	}
	r.agents[conv] = ag
	return ag, nil
}

// Run implements TaskRunner.
func (r *Runner) Run(ctx context.Context, t Task) (string, error) {
	ag, err := r.agentFor(ctx, t.Conv)
	if err != nil {
		return "", err
	}
	input := strings.TrimSpace(t.Input)
	if input == resetCommand {
		ag.Reset()
		if r.Store != nil {
			if err := r.Store.SetConvSession(ctx, t.Conv, ag.SessionID()); err != nil {
				return "", err
			}
		}
		return "Начал новый диалог. Долговременная память осталась.", nil
	}
	if r.System != nil {
		ag.SetSystem(r.System())
	}
	answer, runErr := ag.Run(tools.WithConv(ctx, t.Conv), input)
	if r.Store != nil {
		// Save even after an error: the history is valid and keeps the context.
		sctx := context.WithoutCancel(ctx)
		_ = r.Store.SaveSession(sctx, ag.SessionID(), ag.Messages())
	}
	if runErr != nil {
		return "", runErr
	}
	if answer == "" {
		answer = "(пустой ответ)"
	}
	return answer, nil
}
