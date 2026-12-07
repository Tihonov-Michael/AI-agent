package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"assistant/internal/tools"
)

// The test binary doubles as a fake MCP server: when MCP_FAKE_MODE is set the
// process runs the server loop instead of the tests.
//
// Modes:
//
//	modern        stateless protocol 2026-07-28 (server/discover, _meta required)
//	legacy        initialize handshake (server/discover answers "method not found")
//	modern-future server/discover answers UnsupportedProtocolVersion, only 2030 supported
func TestMain(m *testing.M) {
	if mode := os.Getenv("MCP_FAKE_MODE"); mode != "" {
		runFakeServer(mode)
		return
	}
	os.Exit(m.Run())
}

func runFakeServer(mode string) {
	in := bufio.NewReaderSize(os.Stdin, 1<<20)
	write := func(v any) {
		b, _ := json.Marshal(v)
		os.Stdout.Write(append(b, '\n'))
	}
	reply := func(id json.RawMessage, result map[string]any) {
		if mode == "modern" {
			result["resultType"] = "complete"
		}
		write(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
	}
	fail := func(id json.RawMessage, code int, msg string, data any) {
		e := map[string]any{"code": code, "message": msg}
		if data != nil {
			e["data"] = data
		}
		write(map[string]any{"jsonrpc": "2.0", "id": id, "error": e})
	}
	text := func(s string) map[string]any {
		return map[string]any{"content": []any{map[string]any{"type": "text", "text": s}}, "isError": false}
	}
	var initialized, pongSeen, cancelSeen bool

	for {
		line, err := in.ReadBytes('\n')
		if err != nil {
			return
		}
		var m struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.Unmarshal(line, &m) != nil {
			continue
		}
		hasMeta := strings.Contains(string(m.Params), "io.modelcontextprotocol/protocolVersion")

		switch m.Method {
		case "":
			if string(m.ID) == `"srv-1"` { // the client's answer to our ping
				pongSeen = true
			}
		case "server/discover":
			switch mode {
			case "modern":
				if !hasMeta {
					fail(m.ID, -32602, "missing _meta", nil)
					continue
				}
				reply(m.ID, map[string]any{
					"supportedVersions": []string{"2026-07-28"},
					"capabilities":      map[string]any{"tools": map[string]any{}},
					"instructions":      "modern hints",
					"_meta":             map[string]any{"io.modelcontextprotocol/serverInfo": map[string]any{"name": "fake-modern", "version": "1"}},
				})
			case "modern-future":
				fail(m.ID, -32022, "Unsupported protocol version", map[string]any{"supported": []string{"2030-01-01"}})
			default:
				fail(m.ID, -32601, "Method not found", nil)
			}
		case "initialize":
			if mode != "legacy" {
				fail(m.ID, -32601, "Method not found", nil)
				continue
			}
			reply(m.ID, map[string]any{
				"protocolVersion": "2025-11-25",
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": "fake-legacy", "version": "9"},
				"instructions":    "be nice",
			})
			write(map[string]any{"jsonrpc": "2.0", "id": "srv-1", "method": "ping"})
		case "notifications/initialized":
			initialized = true
		case "notifications/cancelled":
			cancelSeen = true
		case "tools/list":
			if mode == "modern" && !hasMeta {
				fail(m.ID, -32602, "missing _meta", nil)
				continue
			}
			var p struct {
				Cursor string `json:"cursor"`
			}
			_ = json.Unmarshal(m.Params, &p)
			schema := map[string]any{"type": "object", "properties": map[string]any{"text": map[string]any{"type": "string"}}}
			tool := func(name string) map[string]any {
				return map[string]any{"name": name, "description": "tool " + name, "inputSchema": schema}
			}
			if p.Cursor == "" {
				reply(m.ID, map[string]any{
					"tools":      []any{tool("echo"), tool("fail"), tool("boom"), tool("a.b")},
					"nextCursor": "p2",
				})
			} else {
				reply(m.ID, map[string]any{
					"tools": []any{tool("structured"), tool("image"), tool("needs_input"), tool("crash"), tool("sleepy"), tool("status")},
				})
			}
		case "tools/call":
			if mode == "modern" && !hasMeta {
				fail(m.ID, -32602, "missing _meta", nil)
				continue
			}
			var p struct {
				Name      string `json:"name"`
				Arguments struct {
					Text string `json:"text"`
				} `json:"arguments"`
			}
			_ = json.Unmarshal(m.Params, &p)
			switch p.Name {
			case "echo":
				reply(m.ID, text(p.Arguments.Text))
			case "a.b":
				reply(m.ID, text("dot-ok"))
			case "fail":
				reply(m.ID, map[string]any{"content": []any{map[string]any{"type": "text", "text": "bad input"}}, "isError": true})
			case "boom":
				fail(m.ID, -32603, "kaboom", nil)
			case "structured":
				reply(m.ID, map[string]any{"content": []any{}, "structuredContent": map[string]any{"a": 1}})
			case "image":
				reply(m.ID, map[string]any{"content": []any{map[string]any{"type": "image", "data": "AAAA", "mimeType": "image/png"}}})
			case "needs_input":
				write(map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": map[string]any{"resultType": "input_required", "inputRequests": map[string]any{}}})
			case "status":
				reply(m.ID, text(fmt.Sprintf("initialized=%v pong=%v cancel=%v", initialized, pongSeen, cancelSeen)))
			case "crash":
				fmt.Fprintln(os.Stderr, "fatal: crashing on purpose")
				os.Exit(3)
			case "sleepy":
				// never answers
			default:
				fail(m.ID, -32602, "Unknown tool: "+p.Name, nil)
			}
		}
	}
}

func fakeSpec(mode string) ServerSpec {
	return ServerSpec{Command: os.Args[0], Env: map[string]string{"MCP_FAKE_MODE": mode}}
}

func connect(t *testing.T, mode string) (*Client, context.Context) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	c, err := Connect(ctx, "fake", fakeSpec(mode))
	if err != nil {
		t.Fatalf("connect (%s): %v", mode, err)
	}
	t.Cleanup(c.Close)
	return c, ctx
}

func TestModernServer(t *testing.T) {
	c, ctx := connect(t, "modern")
	if !c.Modern() {
		t.Fatal("expected the stateless protocol")
	}
	if name, _ := c.Info(); name != "fake-modern" || c.Instructions() != "modern hints" {
		t.Fatalf("server info not read: %q / %q", name, c.Instructions())
	}
	list, err := c.ListTools(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 10 {
		t.Fatalf("pagination: expected 10 tools from 2 pages, got %d", len(list))
	}

	out, err := c.CallTool(ctx, "echo", json.RawMessage(`{"text":"привет"}`))
	if err != nil || out != "привет" {
		t.Fatalf("echo: %q, %v", out, err)
	}
	if _, err := c.CallTool(ctx, "fail", nil); err == nil || !strings.Contains(err.Error(), "bad input") {
		t.Fatalf("isError must become an error with the tool's text, got %v", err)
	}
	_, err = c.CallTool(ctx, "boom", nil)
	var rpcErr *RPCError
	if !errors.As(err, &rpcErr) || rpcErr.Code != -32603 {
		t.Fatalf("JSON-RPC error expected, got %v", err)
	}
	if out, _ := c.CallTool(ctx, "structured", nil); !strings.Contains(out, `"a":1`) {
		t.Fatalf("structuredContent fallback: %q", out)
	}
	if out, _ := c.CallTool(ctx, "image", nil); !strings.Contains(out, "image/png") || strings.Contains(out, "AAAA") {
		t.Fatalf("image placeholder: %q", out)
	}
	if _, err := c.CallTool(ctx, "needs_input", nil); err == nil || !strings.Contains(err.Error(), "additional input") {
		t.Fatalf("input_required must be reported, got %v", err)
	}
	if _, err := c.CallTool(ctx, "echo", json.RawMessage(`[1,2]`)); err == nil {
		t.Fatal("non-object arguments must be rejected")
	}
}

func TestLegacyFallback(t *testing.T) {
	c, ctx := connect(t, "legacy")
	if c.Modern() {
		t.Fatal("legacy server must not be treated as modern")
	}
	if name, ver := c.Info(); name != "fake-legacy" || ver != "9" || c.Instructions() != "be nice" {
		t.Fatalf("server info: %q %q %q", name, ver, c.Instructions())
	}
	if _, err := c.ListTools(ctx); err != nil {
		t.Fatal(err)
	}
	// The server pinged us during the handshake and sent notifications/initialized
	// was expected; wait briefly for the asynchronous ping answer to arrive.
	var status string
	for i := 0; i < 40; i++ {
		status, _ = c.CallTool(ctx, "status", nil)
		if strings.Contains(status, "pong=true") {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if status != "initialized=true pong=true cancel=false" {
		t.Fatalf("status: %q", status)
	}
}

func TestCancellationIsSentToServer(t *testing.T) {
	c, ctx := connect(t, "modern")
	cctx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	if _, err := c.CallTool(cctx, "sleepy", nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected deadline error, got %v", err)
	}
	out, err := c.CallTool(ctx, "status", nil)
	if err != nil || !strings.Contains(out, "cancel=true") {
		t.Fatalf("server did not get notifications/cancelled: %q %v", out, err)
	}
}

func TestServerCrashFailsCalls(t *testing.T) {
	c, ctx := connect(t, "modern")
	_, err := c.CallTool(ctx, "crash", nil)
	if err == nil || !errors.Is(err, errServerExited) || !strings.Contains(err.Error(), "crashing on purpose") {
		t.Fatalf("expected exit error with the server's stderr, got %v", err)
	}
	if _, err := c.CallTool(ctx, "echo", nil); !errors.Is(err, errServerExited) {
		t.Fatalf("calls after the crash must fail fast, got %v", err)
	}
}

func TestUnsupportedVersionOnly(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err := Connect(ctx, "fake", fakeSpec("modern-future"))
	if err == nil || !strings.Contains(err.Error(), "2030-01-01") {
		t.Fatalf("expected an error listing the server's versions, got %v", err)
	}
}

func TestStartFailureIsReported(t *testing.T) {
	_, err := Connect(context.Background(), "x", ServerSpec{Command: "definitely-not-a-command-xyz"})
	if err == nil || !strings.Contains(err.Error(), "cannot start") {
		t.Fatalf("got %v", err)
	}
}

func writeConfig(t *testing.T, servers map[string]ServerSpec) string {
	t.Helper()
	data, err := json.Marshal(map[string]any{"mcpServers": servers})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "mcp.json")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestManagerRegistersToolsAndRoutesCalls(t *testing.T) {
	modern := fakeSpec("modern")
	modern.Tools = []string{"echo", "nope"} // allowlist, one name does not exist
	cfg, err := LoadConfig(writeConfig(t, map[string]ServerSpec{
		"modern": modern,
		"legacy": fakeSpec("legacy"),
		"broken": {Command: "definitely-not-a-command-xyz"},
		"off":    {Command: "whatever", Disabled: true},
	}))
	if err != nil {
		t.Fatal(err)
	}
	m := Start(context.Background(), cfg)
	defer m.Close()

	reg := tools.NewRegistry()
	m.RegisterTools(reg)

	valid := regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)
	names := map[string]bool{}
	for _, d := range reg.Defs() {
		if !valid.MatchString(d.Function.Name) {
			t.Errorf("tool name %q is not valid for the model API", d.Function.Name)
		}
		names[d.Function.Name] = true
	}
	if !names["modern__echo"] || names["modern__structured"] {
		t.Fatalf("allowlist not applied: %v", names)
	}
	if !names["legacy__a_b"] || !names["legacy__structured"] {
		t.Fatalf("legacy tools missing: %v", names)
	}
	if len(m.Warnings()) != 1 || !strings.Contains(m.Warnings()[0], "nope") {
		t.Fatalf("warnings: %v", m.Warnings())
	}

	ctx := context.Background()
	if out := reg.Execute(ctx, "modern__echo", `{"text":"hi"}`); out != "hi" {
		t.Fatalf("modern__echo: %q", out)
	}
	if out := reg.Execute(ctx, "legacy__a_b", `{}`); out != "dot-ok" {
		t.Fatalf("sanitized name must map back to the original tool: %q", out)
	}
	if out := reg.Execute(ctx, "legacy__fail", `{}`); !strings.HasPrefix(out, "error: bad input") {
		t.Fatalf("tool errors must reach the model: %q", out)
	}

	desc := m.Describe()
	for _, want := range []string{"modern (protocol 2026-07-28", "legacy (legacy protocol", "broken: FAILED"} {
		if !strings.Contains(desc, want) {
			t.Errorf("Describe() misses %q:\n%s", want, desc)
		}
	}
	if strings.Contains(desc, "off") {
		t.Errorf("disabled server must not be listed:\n%s", desc)
	}
	if got := strings.Join(m.Connected(), ","); got != "legacy,modern" {
		t.Fatalf("connected: %s", got)
	}
}

func TestRegistryNameCollisions(t *testing.T) {
	used := map[string]bool{}
	a := registryName("srv", "a.b", used)
	b := registryName("srv", "a_b", used)
	if a != "srv__a_b" || b != "srv__a_b_2" {
		t.Fatalf("got %q and %q", a, b)
	}
	long := registryName("srv", strings.Repeat("x", 100), used)
	if len(long) != 64 {
		t.Fatalf("length %d", len(long))
	}
}

func TestLoadConfig(t *testing.T) {
	if cfg, err := LoadConfig(filepath.Join(t.TempDir(), "none.json")); cfg != nil || err != nil {
		t.Fatalf("missing file must be ignored, got %v %v", cfg, err)
	}
	t.Setenv("MCP_TEST_TOKEN", "abc")
	t.Setenv("MCP_TEST_EMPTY", "")
	cfg, err := LoadConfig(writeConfig(t, map[string]ServerSpec{
		"s": {
			Command: "run",
			Args:    []string{"--token=${MCP_TEST_TOKEN}"},
			Env:     map[string]string{"T": "${MCP_TEST_TOKEN}", "U": "${MCP_TEST_EMPTY}"},
		},
		"off": {Disabled: true, Env: map[string]string{"U": "${MCP_TEST_EMPTY}"}},
	}))
	if err != nil {
		t.Fatal(err)
	}
	s := cfg.Servers["s"]
	if s.Args[0] != "--token=abc" || s.Env["T"] != "abc" || s.Env["U"] != "" {
		t.Fatalf("expansion: %+v", s)
	}
	if len(cfg.Warnings) != 1 || !strings.Contains(cfg.Warnings[0], "MCP_TEST_EMPTY") {
		t.Fatalf("warnings: %v", cfg.Warnings)
	}
	if !cfg.HasEnabledServers() || (&Config{Servers: map[string]ServerSpec{"off": {Disabled: true}}}).HasEnabledServers() {
		t.Fatal("only enabled servers should count")
	}
	if _, err := LoadConfig(writeConfig(t, map[string]ServerSpec{"bad": {}})); err == nil {
		t.Fatal("a server without a command must be rejected")
	}
}
