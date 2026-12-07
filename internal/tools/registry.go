// Package tools holds the tool registry and the built-in tools
// (filesystem, shell, skills).
package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"assistant/internal/llm"
	"assistant/internal/prompt"
)

type Handler func(ctx context.Context, args json.RawMessage) (string, error)

type entry struct {
	def     llm.ToolDef
	handler Handler
}

type Registry struct {
	entries   map[string]entry
	order     []string
	MaxOutput int // bytes; longer tool results are truncated (head + tail)
}

func NewRegistry() *Registry {
	return &Registry{entries: map[string]entry{}, MaxOutput: 20000}
}

// Register adds a tool. schema is a JSON Schema object for the arguments.
func (r *Registry) Register(name, description, schema string, h Handler) {
	if !json.Valid([]byte(schema)) {
		panic("tools: invalid JSON schema for " + name)
	}
	r.entries[name] = entry{
		def: llm.ToolDef{
			Type: "function",
			Function: llm.FunctionDef{
				Name:        name,
				Description: description,
				Parameters:  json.RawMessage(schema),
			},
		},
		handler: h,
	}
	r.order = append(r.order, name)
}

func (r *Registry) Defs() []llm.ToolDef {
	var defs []llm.ToolDef
	for _, n := range r.order {
		defs = append(defs, r.entries[n].def)
	}
	return defs
}

// Execute runs a tool and always returns text for the model: errors are
// returned as "error: ..." so the model can react and retry.
func (r *Registry) Execute(ctx context.Context, name, rawArgs string) string {
	result, _ := r.Run(ctx, name, rawArgs)
	return result
}

// Run is Execute that also reports whether the tool succeeded.
func (r *Registry) Run(ctx context.Context, name, rawArgs string) (result string, ok bool) {
	e, found := r.entries[name]
	if !found {
		return "error: unknown tool " + name, false
	}
	defer func() {
		if p := recover(); p != nil {
			result, ok = fmt.Sprintf("error: tool %s panicked: %v", name, p), false
		}
	}()
	if strings.TrimSpace(rawArgs) == "" {
		rawArgs = "{}"
	}
	out, err := e.handler(ctx, json.RawMessage(rawArgs))
	if err != nil {
		msg := "error: " + err.Error()
		if out != "" {
			msg = out + "\n" + msg
		}
		return Truncate(msg, r.MaxOutput), false
	}
	if out == "" {
		out = "(no output)"
	}
	return Truncate(out, r.MaxOutput), true
}

// Truncate keeps the head and the tail of s when it is longer than max bytes.
func Truncate(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return s
	}
	head := max * 2 / 3
	tail := max - head
	h := strings.ToValidUTF8(s[:head], "")
	t := strings.ToValidUTF8(s[len(s)-tail:], "")
	return fmt.Sprintf("%s\n...[truncated %d bytes]...\n%s", h, len(s)-head-tail, t)
}

func decode(args json.RawMessage, v any) error {
	if err := json.NewDecoder(bytes.NewReader(args)).Decode(v); err != nil {
		return fmt.Errorf("invalid arguments: %w", err)
	}
	return nil
}

// RegisterSkills adds load_skill, which returns the body of a SKILL.md.
func RegisterSkills(reg *Registry, skills []prompt.Skill) {
	if len(skills) == 0 {
		return
	}
	byName := map[string]prompt.Skill{}
	var names []string
	for _, s := range skills {
		byName[s.Name] = s
		names = append(names, s.Name)
	}
	sort.Strings(names)
	reg.Register("load_skill",
		"Load the full instructions of a skill listed in the system prompt. Available: "+strings.Join(names, ", "),
		`{"type":"object","properties":{"name":{"type":"string"}},"required":["name"]}`,
		func(ctx context.Context, args json.RawMessage) (string, error) {
			var a struct {
				Name string `json:"name"`
			}
			if err := decode(args, &a); err != nil {
				return "", err
			}
			s, ok := byName[a.Name]
			if !ok {
				return "", fmt.Errorf("unknown skill %q (available: %s)", a.Name, strings.Join(names, ", "))
			}
			body, err := s.Body()
			if err != nil {
				return "", err
			}
			return fmt.Sprintf("Skill directory: %s\nFiles referenced by the skill are relative to it; read them with read_file.\n\n%s", s.Dir, body), nil
		})
}

type convKey struct{}

// WithConv records which conversation a tool call belongs to (for tools that
// must know it, such as reminders).
func WithConv(ctx context.Context, conv string) context.Context {
	return context.WithValue(ctx, convKey{}, conv)
}

// ConvFrom returns the conversation of the running tool call, "cli" if unknown.
func ConvFrom(ctx context.Context) string {
	if c, ok := ctx.Value(convKey{}).(string); ok && c != "" {
		return c
	}
	return "cli"
}
