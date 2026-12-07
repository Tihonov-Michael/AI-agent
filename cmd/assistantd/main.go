// Command assistantd is the long-running assistant: an HTTP API and a Telegram
// bot put messages into one task queue; workers run them through the agent.
// All interfaces share the memory (SQLite) and the conversations.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"assistant/internal/agent"
	"assistant/internal/app"
	"assistant/internal/daemon"
	"assistant/internal/skills"
)

func main() {
	opts := app.RegisterFlags(flag.CommandLine)
	addr := flag.String("addr", envOr("ASSISTANT_ADDR", "127.0.0.1:8765"), "HTTP API listen address")
	workers := flag.Int("workers", 1, "tasks run in parallel (different conversations); a local model usually handles one at a time")
	flag.Parse()

	token := os.Getenv("ASSISTANT_API_TOKEN")
	if !isLoopback(*addr) && token == "" {
		fatal(fmt.Errorf("the API listens on %s, which is reachable from the network; set ASSISTANT_API_TOKEN (anyone who can call the API can run commands as the assistant)", *addr))
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	a, err := app.New(ctx, *opts, func(msg string) { fmt.Fprintln(os.Stderr, msg) })
	if err != nil {
		fatal(err)
	}
	defer a.Close()
	if a.Store == nil {
		fatal(errors.New("the daemon needs the SQLite database for its task queue; check -db and that the SQLite driver is built in"))
	}

	repo, err := daemon.NewSQLRepo(a.Store.DB())
	if err != nil {
		fatal(err)
	}
	runner := &daemon.Runner{
		NewAgent: func() *agent.Agent { return a.NewAgent(nil) },
		System:   a.System,
		Store:    a.Store,
	}
	disp := &daemon.Dispatcher{Repo: repo, Runner: runner, Workers: *workers, Log: a.Log}

	var bot *daemon.Telegram
	if tok := os.Getenv("TELEGRAM_BOT_TOKEN"); tok != "" {
		allowed, err := parseChats(os.Getenv("TELEGRAM_ALLOWED_CHATS"))
		if err != nil {
			fatal(err)
		}
		bot = &daemon.Telegram{Token: tok, Allowed: allowed, D: disp, Log: a.Log}
		disp.OnDone = bot.Deliver
		if len(allowed) == 0 {
			fmt.Fprintln(os.Stderr, "warning: TELEGRAM_ALLOWED_CHATS is empty: the bot refuses everybody. Write to the bot, it answers with your chat id; put it into TELEGRAM_ALLOWED_CHATS and restart.")
		}
	}

	waitWorkers := disp.Start(ctx)

	srv := &http.Server{
		Addr:              *addr,
		Handler:           (&daemon.Server{D: disp, Token: token}).Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	serverDone := make(chan error, 1)
	go func() { serverDone <- srv.ListenAndServe() }()

	// Reminders are delivered to Telegram: to the chat of the conversation
	// that created them, or to the owner's chat when they came from the CLI.
	reminders := "off"
	var schedDone chan struct{}
	if bot != nil && bot.DefaultChat() != 0 && a.Planner != nil {
		sched := &skills.Scheduler{
			Store: a.Planner, Now: time.Now, Loc: a.Loc, Log: a.Log,
			Notify: func(ctx context.Context, r skills.Reminder, text string) error {
				chat := bot.DefaultChat()
				if rest, ok := strings.CutPrefix(r.Conv, "telegram:"); ok {
					if id, err := strconv.ParseInt(rest, 10, 64); err == nil {
						chat = id
					}
				}
				return bot.SendText(ctx, chat, text)
			},
		}
		schedDone = make(chan struct{})
		go func() { sched.Run(ctx); close(schedDone) }()
		reminders = "on (delivered to Telegram)"
	} else if a.Planner != nil {
		reminders = "stored but not delivered: needs the Telegram bot and TELEGRAM_ALLOWED_CHATS"
	}

	botDone := make(chan struct{})
	if bot != nil {
		go func() { bot.Run(ctx); close(botDone) }()
	} else {
		close(botDone)
	}

	fmt.Printf("assistantd | model=%s gateway=%s\n", opts.Model, opts.Gateway)
	fmt.Printf("api:       http://%s (token %s)\n", *addr, onOff(token != ""))
	fmt.Printf("telegram:  %s\n", onOff(bot != nil))
	fmt.Printf("skills:    %s\n", strings.Join(a.SkillsOn, ", "))
	for _, n := range a.SkillsNotes {
		fmt.Printf("           %s\n", n)
	}
	fmt.Printf("reminders: %s, time zone %s\n", reminders, a.Loc)
	fmt.Printf("shell:     %s\n", a.Shell.Describe())
	fmt.Printf("workers:   %d, database %s\n", *workers, opts.DB)
	fmt.Println("Ctrl+C to stop")

	select {
	case err := <-serverDone:
		if !errors.Is(err, http.ErrServerClosed) {
			fmt.Fprintln(os.Stderr, "error: HTTP server:", err)
		}
		stop()
	case <-ctx.Done():
	}
	sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	srv.Shutdown(sctx)
	waitWorkers()
	<-botDone
	if schedDone != nil {
		<-schedDone
	}
	fmt.Println("stopped")
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func onOff(b bool) string {
	if b {
		return "on"
	}
	return "off"
}

func isLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func parseChats(s string) (map[int64]bool, error) {
	out := map[int64]bool{}
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		id, err := strconv.ParseInt(part, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("TELEGRAM_ALLOWED_CHATS: %q is not a chat id", part)
		}
		out[id] = true
	}
	return out, nil
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "error:", err)
	os.Exit(1)
}
