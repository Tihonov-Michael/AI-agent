// Run "go run launcher.go" from the project root to open the launcher.
package main

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const defaultGateway = "http://localhost:4000/v1"

var actions = []string{"setup", "start", "cli", "daemon", "remote", "status", "stop"}

var labels = []string{
	"Подготовить настройки",
	"Запустить LiteLLM и песочницу",
	"Открыть локальный CLI",
	"Запустить демон (HTTP и Telegram)",
	"Подключить CLI к демону",
	"Проверить состояние контейнеров",
	"Остановить контейнеры",
}

type options struct {
	resume bool
	conv   string
	window bool
}

func main() {
	action, args := "menu", os.Args[1:]
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		action, args = strings.ToLower(args[0]), args[1:]
	}
	flags := flag.NewFlagSet("launcher", flag.ExitOnError)
	var opts options
	flags.BoolVar(&opts.resume, "resume", false, "continue the last local conversation")
	flags.StringVar(&opts.conv, "conv", "cli", "remote conversation name")
	flags.BoolVar(&opts.window, "window", false, "running in a separate console")
	flags.Parse(args)
	if opts.window {
		action = os.Getenv("AGENT_WINDOW_ACTION")
		opts.conv = os.Getenv("AGENT_WINDOW_CONV")
		opts.resume = os.Getenv("AGENT_WINDOW_RESUME") == "true"
		if err := attachConsole(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
	if err := run(action, opts); err != nil {
		fmt.Fprintln(os.Stderr, err)
		if opts.window {
			fmt.Print("Нажми Enter, чтобы закрыть окно.")
			_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
		}
		os.Exit(1)
	}
}

func run(action string, opts options) error {
	if action != "menu" {
		return runAction(action, opts)
	}

	// Ctrl+C reaches the foreground assistant too. Keep the menu alive so it
	// can offer the next action after the assistant stops.
	interrupts := make(chan os.Signal, 1)
	signal.Notify(interrupts, os.Interrupt)
	defer signal.Stop(interrupts)

	input := bufio.NewReader(os.Stdin)
	windows := make(map[string]<-chan struct{})
	_, helperErr := os.Stat("Start-Agent.cmd")
	useWindows := runtime.GOOS == "windows" && helperErr == nil
	for {
		fmt.Println()
		for i, label := range labels {
			fmt.Printf("%d. %s\n", i+1, label)
		}
		fmt.Print("Номер действия (0 — выход): ")
		line, err := input.ReadString('\n')
		if err != nil && (err != io.EOF || line == "") {
			if err == io.EOF {
				return nil
			}
			return err
		}
		number, err := strconv.Atoi(strings.TrimSpace(line))
		if err != nil || number < 0 || number > len(actions) {
			fmt.Println("Выбери один из пунктов меню.")
			continue
		}
		if number == 0 {
			return nil
		}

		selected := actions[number-1]
		if useWindows && (selected == "cli" || selected == "daemon" || selected == "remote") {
			if done := windows[selected]; done != nil {
				select {
				case <-done:
				default:
					fmt.Println("Окно для этого действия уже открыто.")
					continue
				}
			}
			windows[selected], err = openWindow(selected, opts)
		} else {
			err = runAction(selected, opts)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
		}
	}
}

func openWindow(action string, opts options) (<-chan struct{}, error) {
	path, err := os.Executable()
	if err != nil {
		return nil, err
	}
	// Windows' start command opens a new console. Pass user values in the
	// environment so cmd.exe sees only fixed arguments.
	cmd := exec.Command("cmd.exe", "/d", "/c", `.\Start-Agent.cmd`, "--window")
	cmd.Env = append(os.Environ(),
		"AGENT_WINDOW_EXE="+path,
		"AGENT_WINDOW_ACTION="+action,
		"AGENT_WINDOW_CONV="+opts.conv,
		"AGENT_WINDOW_RESUME="+strconv.FormatBool(opts.resume),
	)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	return done, nil
}

func attachConsole() error {
	// This mode is only used by the optional Windows shortcut.
	in, err := os.Open("CONIN$")
	if err != nil {
		return err
	}
	out, err := os.OpenFile("CONOUT$", os.O_WRONLY, 0)
	if err != nil {
		in.Close()
		return err
	}
	os.Stdin, os.Stdout, os.Stderr = in, out, out
	return nil
}

func runAction(action string, opts options) error {
	switch action {
	case "setup", "start", "cli", "daemon":
		if err := initializeSettings(); err != nil {
			return err
		}
	case "remote", "status", "stop":
	default:
		return fmt.Errorf("неизвестное действие %q, доступные: %s", action, strings.Join(actions, ", "))
	}

	if action == "setup" {
		fmt.Println("Модель и LiteLLM: deploy/.env")
		fmt.Println("Telegram, GitHub, поиск и календарь: assistant.local.json")
		fmt.Println("MCP-серверы: mcp.json")
		return nil
	}
	if action == "status" {
		return execute(compose(nil, "ps"))
	}
	if action == "stop" {
		return execute(compose(nil, "stop"))
	}

	settings, err := readSettings()
	if err != nil {
		return err
	}

	if action != "remote" {
		if err := startServices(settings); err != nil {
			return err
		}
	}

	args := []string{"run", "./cmd/assistant", "-remote="}
	switch action {
	case "start":
		return nil
	case "cli":
		if opts.resume {
			args = append(args, "-resume")
		}
	case "daemon":
		args = []string{"run", "./cmd/assistantd"}
	case "remote":
		url := settings.value("ASSISTANT_REMOTE", "http://127.0.0.1:8765")
		args = []string{"run", "./cmd/assistant", "-remote", url, "-conv=" + opts.conv}
	}
	return execute(settings.command("go", args...))
}

type settings map[string]string

func readSettings() (settings, error) {
	s := make(settings)
	data, err := os.ReadFile("assistant.local.json")
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(strings.TrimPrefix(string(data), "\ufeff")), &s); err != nil || s == nil {
		return nil, fmt.Errorf("assistant.local.json должен содержать объект со строковыми настройками")
	}
	return s, nil
}

func (s settings) value(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	if value := s[name]; value != "" {
		return value
	}
	return fallback
}

func (s settings) command(name string, args ...string) *exec.Cmd {
	cmd := exec.Command(name, args...)
	cmd.Env = os.Environ()
	for key, value := range s {
		if value != "" && os.Getenv(key) == "" {
			cmd.Env = append(cmd.Env, key+"="+value)
		}
	}
	return cmd
}

func initializeSettings() error {
	if _, err := os.Stat("deploy/.env"); errors.Is(err, os.ErrNotExist) {
		data, err := os.ReadFile("deploy/.env.example")
		if err != nil {
			return err
		}
		var secret [48]byte
		if _, err := rand.Read(secret[:]); err != nil {
			return err
		}
		dotenv := strings.NewReplacer(
			"sk-change-me-too", "sk-"+hex.EncodeToString(secret[32:]),
			"sk-change-me", "sk-"+hex.EncodeToString(secret[:16]),
			"POSTGRES_PASSWORD=change-me", "POSTGRES_PASSWORD="+hex.EncodeToString(secret[16:32]),
		).Replace(string(data))
		if err := createSettings("deploy/.env", []byte(dotenv)); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}

	const local = `{
  "ASSISTANT_SANDBOX": "assistant-sandbox",
  "ASSISTANT_TZ": "",
  "TELEGRAM_BOT_TOKEN": "",
  "TELEGRAM_ALLOWED_CHATS": "",
  "TAVILY_API_KEY": "",
  "GITHUB_TOKEN": "",
  "ASSISTANT_ICS_URLS": ""
}`
	if err := createSettings("assistant.local.json", []byte(local+"\n")); err != nil {
		return err
	}

	if _, err := os.Stat("mcp.json"); errors.Is(err, os.ErrNotExist) {
		sample, err := os.ReadFile("mcp.json.example")
		if err != nil {
			return err
		}
		var mcp struct {
			Servers map[string]map[string]any `json:"mcpServers"`
		}
		if err := json.Unmarshal(sample, &mcp); err != nil {
			return err
		}
		for _, server := range mcp.Servers {
			server["disabled"] = true
		}
		if server := mcp.Servers["memory"]; runtime.GOOS != "windows" && server != nil {
			server["command"] = "npx"
			server["args"] = []string{"-y", "@modelcontextprotocol/server-memory"}
		}
		data, err := json.MarshalIndent(mcp, "", "  ")
		if err != nil {
			return err
		}
		return createSettings("mcp.json", append(data, '\n'))
	} else {
		return err
	}
}

func createSettings(path string, data []byte) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		return nil
	}
	if err != nil {
		return err
	}
	_, writeErr := file.Write(data)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		_ = os.Remove(path)
		return err
	}
	return nil
}

func compose(s settings, args ...string) *exec.Cmd {
	return s.command("docker", append([]string{"compose", "--env-file", "deploy/.env", "-f", "deploy/docker-compose.yml"}, args...)...)
}

func execute(cmd *exec.Cmd) error {
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}

func startServices(s settings) error {
	key := s.value("GATEWAY_API_KEY", "")
	if key == "" {
		cmd := compose(s, "config", "--format", "json")
		cmd.Stderr = os.Stderr
		data, err := cmd.Output()
		if err != nil {
			return fmt.Errorf("чтение настроек Docker Compose: %w", err)
		}
		var config struct {
			Services map[string]struct {
				Environment map[string]string `json:"environment"`
			} `json:"services"`
		}
		if err := json.Unmarshal(data, &config); err != nil {
			return fmt.Errorf("разбор настроек Docker Compose: %w", err)
		}
		key = config.Services["litellm"].Environment["LITELLM_MASTER_KEY"]
		if key == "" {
			return errors.New("укажи LITELLM_MASTER_KEY в deploy/.env")
		}
		s["GATEWAY_API_KEY"] = key
	}
	if err := execute(compose(s, "up", "-d")); err != nil {
		return fmt.Errorf("запуск Docker Compose: %w", err)
	}

	fmt.Println("Жду запуска LiteLLM...")
	url := strings.TrimRight(s.value("GATEWAY_URL", defaultGateway), "/") + "/models"
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	client := &http.Client{Timeout: 2 * time.Second}
	for range 25 {
		resp, err := client.Do(req)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				fmt.Println("LiteLLM готов.")
				return nil
			}
			if resp.StatusCode == http.StatusUnauthorized {
				return errors.New("LiteLLM отклонил ключ GATEWAY_API_KEY")
			}
		}
		time.Sleep(2 * time.Second)
	}
	return errors.New("шлюз не ответил, проверь состояние контейнеров и логи LiteLLM")
}
