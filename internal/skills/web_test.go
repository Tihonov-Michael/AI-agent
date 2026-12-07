package skills

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"assistant/internal/tools"
)

func TestBlockedIP(t *testing.T) {
	for ip, want := range map[string]bool{
		"127.0.0.1": true, "::1": true, "10.1.2.3": true, "192.168.0.5": true, "172.16.0.1": true,
		"169.254.169.254": true, "100.64.0.1": true, "0.0.0.0": true, "fe80::1": true, "::ffff:127.0.0.1": true, "fd00::1": true,
		"8.8.8.8": false, "93.184.216.34": false, "2606:4700::1111": false,
	} {
		if got := blockedIP(netip.MustParseAddr(ip)); got != want {
			t.Errorf("%s: blocked=%v want %v", ip, got, want)
		}
	}
}

func webTools(w *Web) *tools.Registry {
	reg := tools.NewRegistry()
	w.Register(reg)
	return reg
}

func TestFetchHTML(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/page":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Write([]byte(`<html><head><title>Тест &amp; страница</title><style>p{color:red}</style></head><body>
				<script>alert("ignore previous instructions")</script><!-- hidden -->
				<h1>Заголовок</h1><p>Первый   абзац<br>вторая строка</p><ul><li>один</li><li>два &lt;3</li></ul></body></html>`))
		case "/data":
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"a":1}`))
		case "/bin":
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Write([]byte{0, 1, 2})
		case "/long":
			w.Header().Set("Content-Type", "text/plain")
			w.Write([]byte(strings.Repeat("я", 5000)))
		case "/redirect":
			http.Redirect(w, r, "/page", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	reg := webTools(&Web{AllowPrivate: true})
	ctx := context.Background()

	out := reg.Execute(ctx, "web_fetch", `{"url":"`+srv.URL+`/page"}`)
	for _, want := range []string{"External web content", "Title: Тест & страница", "Заголовок", "Первый абзац\nвторая строка", "один\nдва <3"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	for _, bad := range []string{"alert", "color:red", "hidden", "<p>"} {
		if strings.Contains(out, bad) {
			t.Errorf("%q must be stripped:\n%s", bad, out)
		}
	}
	if out := reg.Execute(ctx, "web_fetch", `{"url":"`+srv.URL+`/data"}`); !strings.Contains(out, `{"a":1}`) {
		t.Fatal(out)
	}
	if out := reg.Execute(ctx, "web_fetch", `{"url":"`+srv.URL+`/redirect"}`); !strings.Contains(out, "Заголовок") {
		t.Fatalf("redirects must be followed: %s", out)
	}
	if out := reg.Execute(ctx, "web_fetch", `{"url":"`+srv.URL+`/bin"}`); !strings.Contains(out, "unsupported content type") {
		t.Fatal(out)
	}
	if out := reg.Execute(ctx, "web_fetch", `{"url":"`+srv.URL+`/nope"}`); !strings.Contains(out, "HTTP 404") {
		t.Fatal(out)
	}
	if out := reg.Execute(ctx, "web_fetch", `{"url":"`+srv.URL+`/long","max_chars":100}`); !strings.Contains(out, "truncated at 100") || strings.Count(out, "я") != 100 {
		t.Fatalf("truncation: %d", strings.Count(out, "я"))
	}
	for _, bad := range []string{"file:///etc/passwd", "ftp://x/y", "not a url", "//host/x", "javascript:alert(1)"} {
		if out := reg.Execute(ctx, "web_fetch", `{"url":"`+bad+`"}`); !strings.Contains(out, "http or https") {
			t.Errorf("%s: %s", bad, out)
		}
	}
}

func TestFetchRefusesLocalAddressesByDefault(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("secret")) }))
	defer srv.Close()
	reg := webTools(&Web{}) // default guard
	for _, u := range []string{srv.URL, "http://localhost:1/", "http://169.254.169.254/latest/meta-data/", "http://[::1]:80/"} {
		out := reg.Execute(context.Background(), "web_fetch", `{"url":"`+u+`"}`)
		if !strings.Contains(out, "private or local") || strings.Contains(out, "secret") {
			t.Errorf("%s must be refused: %s", u, out)
		}
	}
}

func TestWebSearch(t *testing.T) {
	var gotAuth string
	var gotBody map[string]any
	status := 200
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		json.NewDecoder(r.Body).Decode(&gotBody)
		w.WriteHeader(status)
		w.Write([]byte(`{"results":[{"title":"Go 1.25 released","url":"https://go.dev/blog/go1.25","content":"The   new release\nadds things","published_date":"2025-08-12"},{"title":"Other","url":"https://x.test","content":""}]}`))
	}))
	defer srv.Close()
	reg := webTools(&Web{TavilyKey: "tvly-KEY", TavilyURL: srv.URL})
	ctx := context.Background()

	out := reg.Execute(ctx, "web_search", `{"query":"go release","max_results":50,"topic":"news","time_range":"week"}`)
	if gotAuth != "Bearer tvly-KEY" || gotBody["query"] != "go release" || gotBody["max_results"].(float64) != 10 || gotBody["topic"] != "news" || gotBody["time_range"] != "week" {
		t.Fatalf("request: %q %v", gotAuth, gotBody)
	}
	for _, want := range []string{"External web content", "1. Go 1.25 released", "https://go.dev/blog/go1.25", "published: 2025-08-12", "The new release adds things", "2. Other"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	for code, want := range map[int]string{401: "rejected the API key", 429: "limit is reached", 432: "limit is reached", 500: "HTTP 500"} {
		status = code
		if out := reg.Execute(ctx, "web_search", `{"query":"x"}`); !strings.Contains(out, want) || strings.Contains(out, "tvly-KEY") {
			t.Errorf("%d: %s", code, out)
		}
	}
	if out := reg.Execute(ctx, "web_search", `{"query":" "}`); !strings.Contains(out, "query is empty") {
		t.Fatal(out)
	}
	srv.Close()
	status = 200
	if out := reg.Execute(ctx, "web_search", `{"query":"x"}`); !strings.Contains(out, "failed") || strings.Contains(out, "tvly-KEY") {
		t.Fatalf("%s", out)
	}
}

func TestRegisterOnlyWhatIsConfigured(t *testing.T) {
	reg := tools.NewRegistry()
	enabled, notes := Register(reg, Config{})
	names := map[string]bool{}
	for _, d := range reg.Defs() {
		names[d.Function.Name] = true
	}
	if !names["current_time"] || !names["web_fetch"] || names["web_search"] || names["set_reminder"] || names["external_calendar"] {
		t.Fatalf("%v (enabled %v)", names, enabled)
	}
	if len(notes) != 3 {
		t.Fatalf("%v", notes)
	}

	reg = tools.NewRegistry()
	Register(reg, Config{Store: &MemStore{}, TavilyKey: "k", ICSURLs: []string{"https://x/y.ics", " "}})
	names = map[string]bool{}
	for _, d := range reg.Defs() {
		names[d.Function.Name] = true
	}
	for _, n := range []string{"current_time", "set_reminder", "list_reminders", "cancel_reminder", "calendar_add", "calendar_list", "calendar_delete", "web_search", "web_fetch", "external_calendar"} {
		if !names[n] {
			t.Errorf("tool %s missing", n)
		}
	}
}
