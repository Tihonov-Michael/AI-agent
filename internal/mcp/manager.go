package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"assistant/internal/tools"
)

const (
	connectTimeout = 2 * time.Minute // npx may need to download the server first
	callTimeout    = 2 * time.Minute
	maxDescription = 800
)

type regTool struct {
	Tool
	regName string // name in the tool registry (what the model sees)
}

type serverState struct {
	name     string
	client   *Client
	tools    []regTool
	err      error
	warnings []string
}

// Manager owns all connected MCP servers.
type Manager struct {
	servers []*serverState
}

// Start connects to every enabled server in parallel. A server that fails to
// start does not stop the others; its error is kept for Describe.
func Start(ctx context.Context, cfg *Config) *Manager {
	names := cfg.enabledNames()
	states := make([]*serverState, len(names))
	var wg sync.WaitGroup
	for i, name := range names {
		wg.Add(1)
		go func() {
			defer wg.Done()
			states[i] = connectOne(ctx, name, cfg.Servers[name])
		}()
	}
	wg.Wait()
	return &Manager{servers: states}
}

func connectOne(ctx context.Context, name string, spec ServerSpec) *serverState {
	st := &serverState{name: name}
	cctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	c, err := Connect(cctx, name, spec)
	if err != nil {
		st.err = err
		return st
	}
	all, err := c.ListTools(cctx)
	if err != nil {
		c.Close()
		st.err = err
		return st
	}
	st.client = c
	if len(spec.Tools) == 0 {
		for _, t := range all {
			st.tools = append(st.tools, regTool{Tool: t})
		}
		return st
	}
	byName := map[string]Tool{}
	for _, t := range all {
		byName[t.Name] = t
	}
	for _, want := range spec.Tools {
		if t, ok := byName[want]; ok {
			st.tools = append(st.tools, regTool{Tool: t})
		} else {
			st.warnings = append(st.warnings, fmt.Sprintf("%s: tool %q from the allowlist does not exist on the server", name, want))
		}
	}
	return st
}

var badNameChars = regexp.MustCompile(`[^a-zA-Z0-9_-]`)

// registryName builds a model-safe unique tool name: <server>__<tool>.
func registryName(server, tool string, used map[string]bool) string {
	base := badNameChars.ReplaceAllString(server+"__"+tool, "_")
	if len(base) > 64 {
		base = base[:64]
	}
	name := base
	for i := 2; used[name]; i++ {
		suffix := fmt.Sprintf("_%d", i)
		name = base[:min(len(base), 64-len(suffix))] + suffix
	}
	used[name] = true
	return name
}

// RegisterTools adds every MCP tool to the registry. Call it before the agent
// is created, so that tool definitions are counted in the context budget.
func (m *Manager) RegisterTools(reg *tools.Registry) {
	used := map[string]bool{}
	for _, st := range m.servers {
		if st.client == nil {
			continue
		}
		for i := range st.tools {
			t := &st.tools[i]
			t.regName = registryName(st.name, t.Name, used)
			desc := strings.TrimSpace(t.Description)
			if len(desc) > maxDescription {
				desc = strings.ToValidUTF8(desc[:maxDescription], "") + "..."
			}
			desc = fmt.Sprintf("[MCP server %s] %s", st.name, desc)
			schema := string(t.InputSchema)
			if strings.TrimSpace(schema) == "" || strings.TrimSpace(schema) == "null" {
				schema = `{"type":"object","properties":{}}`
			}
			client, original := st.client, t.Name
			reg.Register(t.regName, desc, schema, func(ctx context.Context, args json.RawMessage) (string, error) {
				cctx, cancel := context.WithTimeout(ctx, callTimeout)
				defer cancel()
				return client.CallTool(cctx, original, args)
			})
		}
	}
}

// Connected returns the names of the servers that started successfully.
func (m *Manager) Connected() []string {
	var names []string
	for _, st := range m.servers {
		if st.client != nil {
			names = append(names, st.name)
		}
	}
	return names
}

// ServerStatus is the outcome of connecting to one server.
type ServerStatus struct {
	Name   string
	OK     bool
	Error  string
	Modern bool // stateless protocol 2026-07-28 (false: legacy initialize)
	Tools  int
}

// Status reports the connection result of every started server.
func (m *Manager) Status() []ServerStatus {
	var out []ServerStatus
	for _, st := range m.servers {
		s := ServerStatus{Name: st.name, OK: st.client != nil}
		if st.err != nil {
			s.Error = st.err.Error()
		}
		if st.client != nil {
			s.Modern = st.client.Modern()
			s.Tools = len(st.tools)
		}
		out = append(out, s)
	}
	return out
}

// Warnings returns configuration warnings found while connecting.
func (m *Manager) Warnings() []string {
	var w []string
	for _, st := range m.servers {
		w = append(w, st.warnings...)
	}
	return w
}

// Describe is a human-readable status, one line per server.
func (m *Manager) Describe() string {
	if len(m.servers) == 0 {
		return "no MCP servers configured"
	}
	var b strings.Builder
	for _, st := range m.servers {
		if st.client == nil {
			fmt.Fprintf(&b, "%s: FAILED: %v\n", st.name, st.err)
			continue
		}
		mode := "legacy protocol"
		if st.client.Modern() {
			mode = "protocol " + modernVersion
		}
		var names []string
		for _, t := range st.tools {
			names = append(names, t.regName)
		}
		sort.Strings(names)
		list := strings.Join(names, ", ")
		if len(names) > 12 {
			list = strings.Join(names[:12], ", ") + fmt.Sprintf(", ... and %d more", len(names)-12)
		}
		fmt.Fprintf(&b, "%s (%s, %d tools): %s\n", st.name, mode, len(names), list)
	}
	return strings.TrimRight(b.String(), "\n")
}

// Close stops all servers.
func (m *Manager) Close() {
	var wg sync.WaitGroup
	for _, st := range m.servers {
		if st.client == nil {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			st.client.Close()
		}()
	}
	wg.Wait()
}

// ServerSpec describes one MCP server to launch (stdio transport).
type ServerSpec struct {
	Command  string            `json:"command"`
	Args     []string          `json:"args"`
	Env      map[string]string `json:"env"`
	Cwd      string            `json:"cwd"`
	Disabled bool              `json:"disabled"`
	// Tools is an optional allowlist of the server's own tool names. Empty
	// means all tools. Fewer tools means fewer tokens spent on definitions.
	Tools []string `json:"tools"`
}

// Config is the content of mcp.json. The layout follows the format that most
// MCP clients use, so server entries can be copied from their documentation.
type Config struct {
	Servers  map[string]ServerSpec `json:"mcpServers"`
	Warnings []string              `json:"-"`
}

// LoadConfig reads the file. A missing file is not an error: it returns nil.
// ${VAR} references in command, args, env values and cwd are replaced with
// environment variables, so secrets can stay out of the file.
func LoadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	for name, spec := range cfg.Servers {
		if spec.Disabled {
			continue
		}
		if spec.Command == "" {
			return nil, fmt.Errorf("%s: server %q has no command", path, name)
		}
		expand := func(s string) string {
			return os.Expand(s, func(key string) string {
				v := os.Getenv(key)
				if v == "" {
					cfg.Warnings = append(cfg.Warnings, fmt.Sprintf("%s: environment variable %s is not set", name, key))
				}
				return v
			})
		}
		spec.Command = expand(spec.Command)
		spec.Cwd = expand(spec.Cwd)
		for i, a := range spec.Args {
			spec.Args[i] = expand(a)
		}
		env := map[string]string{}
		for k, v := range spec.Env {
			env[k] = expand(v)
		}
		spec.Env = env
		cfg.Servers[name] = spec
	}
	return &cfg, nil
}

func (c *Config) HasEnabledServers() bool {
	for _, server := range c.Servers {
		if !server.Disabled {
			return true
		}
	}
	return false
}

// enabledNames returns the names of servers to start, in a stable order.
func (c *Config) enabledNames() []string {
	var names []string
	for n, s := range c.Servers {
		if !s.Disabled {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	return names
}

func envList(m map[string]string) []string {
	var out []string
	for k, v := range m {
		out = append(out, k+"="+v)
	}
	sort.Strings(out)
	return out
}
