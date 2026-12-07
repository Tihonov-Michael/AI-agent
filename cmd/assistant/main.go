// Command assistant is the CLI interface of the personal assistant. It runs
// the agent in its own process, or, with -remote, talks to the daemon
// (assistantd) and shares its conversations, memory and task queue.
package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"time"

	"assistant/internal/agent"
	"assistant/internal/app"
	"assistant/internal/daemon"
	"assistant/internal/mcp"
	"assistant/internal/memory"
)

func main() {
	opts := app.RegisterFlags(flag.CommandLine)
	showThinking := flag.Bool("show-thinking", false, "print the model's reasoning to stderr")
	resume := flag.Bool("resume", false, "continue the most recent saved conversation")
	remote := flag.String("remote", os.Getenv("ASSISTANT_REMOTE"), "URL of the assistant daemon, e.g. http://127.0.0.1:8765 (empty = run the agent in this process)")
	conv := flag.String("conv", "cli", "conversation name when using -remote")
	flag.Parse()

	if *remote != "" {
		runRemote(*remote, os.Getenv("ASSISTANT_API_TOKEN"), *conv)
		return
	}

	a, err := app.New(context.Background(), *opts, func(msg string) {
		if strings.HasPrefix(msg, "warning") {
			fmt.Fprintln(os.Stderr, msg)
		} else {
			fmt.Println(msg)
		}
	})
	if err != nil {
		fatal(err)
	}
	defer a.Close()

	ag := a.NewAgent(os.Stdout)
	if *showThinking {
		ag.Think = os.Stderr
	}
	if *resume && a.Store != nil {
		id, msgs, ok, err := a.Store.LatestSession(context.Background())
		switch {
		case err != nil:
			fmt.Fprintf(os.Stderr, "warning: cannot resume: %v\n", err)
		case ok:
			ag.Restore(id, msgs)
			a.Log.Info("session.resumed", "session_id", id, "messages", len(msgs))
			fmt.Printf("resumed conversation %s (%d messages)\n", id, len(msgs))
		default:
			fmt.Println("no saved conversation to resume")
		}
	}
	save := func() {
		if a.Store == nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := a.Store.SaveSession(ctx, ag.SessionID(), ag.Messages()); err != nil {
			fmt.Fprintf(os.Stderr, "warning: cannot save conversation: %v\n", err)
		}
	}

	fmt.Printf("assistant | model=%s gateway=%s\n", opts.Model, opts.Gateway)
	fmt.Printf("workdir:  %s\n", a.Paths.WorkDir)
	if opts.LogFile != "" {
		fmt.Printf("log:      %s (session %s)\n", opts.LogFile, ag.SessionID())
	}
	if a.Mem != nil {
		fmt.Printf("memory:   %s (embeddings: %s)\n", opts.DB, opts.EmbedModel)
	}
	fmt.Printf("skills:   %s\n", strings.Join(a.SkillsOn, ", "))
	for _, n := range a.SkillsNotes {
		fmt.Printf("          %s\n", n)
	}
	fmt.Printf("shell:    %s\n", a.Shell.Describe())
	fmt.Printf("loaded:   %d AGENTS.md, %d skill(s)\n", len(a.Agents), len(a.Skills))
	if a.MCP != nil {
		for _, l := range strings.Split(a.MCP.Describe(), "\n") {
			fmt.Printf("mcp:      %s\n", l)
		}
	}
	// System prompt + tool definitions are sent with every request; if they
	// already fill a big part of the window, there is little room left to work.
	if used, limit := ag.Stats(); used > limit*3/10 {
		fmt.Printf("warning:  the system prompt and tool definitions already use ~%d of %d tokens; limit MCP tools with the \"tools\" list in mcp.json or raise -context-limit\n", used, limit)
	}
	fmt.Println("commands: /help /reset /compact /tokens /mcp /facts /exit")
	fmt.Println()

	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 1<<20), 1<<20)
	for {
		fmt.Print("you> ")
		if !in.Scan() {
			fmt.Println()
			return
		}
		line := strings.TrimSpace(in.Text())
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "/") {
			if handleCommand(line, ag, a.MCP, a.Mem, save) {
				return
			}
			continue
		}
		runTurn(ag, line)
		save()
	}
}

// runTurn runs one user message. Ctrl+C cancels the turn, not the program.
func runTurn(ag *agent.Agent, input string) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	answer, err := ag.Run(ctx, input)
	switch {
	case ctx.Err() != nil:
		fmt.Println("\n(cancelled)")
	case err != nil:
		fmt.Printf("\nerror: %v\n", err)
	case answer == "":
		fmt.Println("\n(empty response)")
	default:
		fmt.Printf("\n%s\n", answer)
	}
	used, limit := ag.Stats()
	fmt.Printf("\n[context ~%d/%d tokens]\n\n", used, limit)
}

// handleCommand returns true if the program should exit.
func handleCommand(line string, ag *agent.Agent, mgr *mcp.Manager, mem *memory.Memory, save func()) bool {
	fields := strings.Fields(line)
	switch fields[0] {
	case "/exit", "/quit":
		return true
	case "/reset":
		ag.Reset()
		fmt.Printf("conversation reset (new session %s)\n", ag.SessionID())
	case "/compact":
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		defer stop()
		ok, err := ag.Compact(ctx)
		switch {
		case err != nil:
			fmt.Printf("error: %v\n", err)
		case ok:
			used, limit := ag.Stats()
			fmt.Printf("compacted (~%d/%d tokens)\n", used, limit)
			save()
		default:
			fmt.Println("nothing to compact yet")
		}
	case "/tokens":
		used, limit := ag.Stats()
		t := ag.Totals()
		fmt.Printf("context ~%d/%d tokens (estimate)\n", used, limit)
		fmt.Printf("this conversation (as reported by the gateway): %d model calls, %d prompt + %d completion tokens\n",
			t.Calls, t.PromptTokens, t.CompletionTokens)
	case "/facts":
		showFacts(mem, fields[1:])
	case "/mcp":
		if mgr == nil {
			fmt.Println("no MCP servers configured (see mcp.json.example)")
		} else {
			fmt.Println(mgr.Describe())
		}
	case "/help":
		fmt.Println("/reset    start a new conversation\n/compact  summarize older messages now\n/tokens   show estimated context usage\n/mcp      show connected MCP servers and their tools\n/facts    list long-term memory (\"/facts reindex\" builds missing embeddings)\n/exit     quit")
	default:
		fmt.Println("unknown command, try /help")
	}
	return false
}

// showFacts implements /facts.
func showFacts(mem *memory.Memory, args []string) {
	if mem == nil {
		fmt.Println("memory is disabled (see -db)")
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if len(args) > 0 && args[0] == "reindex" {
		n, err := mem.Reindex(ctx)
		if err != nil {
			fmt.Printf("reindex stopped after %d facts: %v\n", n, err)
			return
		}
		fmt.Printf("indexed %d fact(s)\n", n)
		return
	}
	facts, err := mem.List(ctx)
	switch {
	case err != nil:
		fmt.Printf("error: %v\n", err)
	case len(facts) == 0:
		fmt.Println("memory is empty")
	default:
		for _, f := range facts {
			mark := " "
			if f.Vec == nil {
				mark = "!" // no embedding: only keyword search finds it
			}
			fmt.Printf("#%d%s %s  %s\n", f.ID, mark, f.Created.Format("2006-01-02"), f.Text)
		}
		fmt.Println("(! = not indexed for semantic search, run /facts reindex)")
	}
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "error:", err)
	os.Exit(1)
}

// runRemote is the CLI as a thin client: the daemon runs the agent, so the
// conversation, memory and queue are shared with Telegram and other clients.
func runRemote(url, token, conv string) {
	c := daemon.NewClient(url, token)
	fmt.Printf("assistant | daemon %s, conversation %q\n", url, conv)
	fmt.Println("commands: /new (new conversation) /exit")
	fmt.Println()
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 1<<20), 1<<20)
	for {
		fmt.Print("you> ")
		if !in.Scan() {
			fmt.Println()
			return
		}
		line := strings.TrimSpace(in.Text())
		switch line {
		case "":
			continue
		case "/exit", "/quit":
			return
		case "/reset":
			line = "/new"
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		answer, err := c.Ask(ctx, conv, line)
		cancelled := ctx.Err() != nil
		stop()
		switch {
		case cancelled:
			fmt.Println("\n(stopped waiting; the daemon may still finish the task)")
		case err != nil:
			fmt.Printf("\nerror: %v\n\n", err)
		default:
			fmt.Printf("\n%s\n\n", answer)
		}
	}
}
