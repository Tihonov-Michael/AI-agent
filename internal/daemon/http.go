package daemon

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Server is the HTTP API of the daemon.
type Server struct {
	D       *Dispatcher
	Token   string        // if set, every request needs "Authorization: Bearer <token>"
	MaxWait time.Duration // longest a request may wait for an answer (default 20 min)
}

type taskJSON struct {
	ID     int64  `json:"id"`
	Status string `json:"status"`
	Result string `json:"result,omitempty"`
	Error  string `json:"error,omitempty"`
}

func toJSON(t Task) taskJSON {
	return taskJSON{ID: t.ID, Status: t.Status, Result: t.Result, Error: t.Error}
}

// Handler returns the HTTP handler.
//
//	POST /v1/tasks         {"conv":"cli","input":"...","source":"cli","wait":true}
//	GET  /v1/tasks/{id}    ?wait=1 blocks until the task has finished
//	GET  /healthz
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("POST /v1/tasks", s.auth(s.create))
	mux.HandleFunc("GET /v1/tasks/{id}", s.auth(s.get))
	return mux
}

func (s *Server) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.Token != "" {
			got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			if subtle.ConstantTimeCompare([]byte(got), []byte(s.Token)) != 1 {
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
				return
			}
		}
		next(w, r)
	}
}

func (s *Server) maxWait() time.Duration {
	if s.MaxWait > 0 {
		return s.MaxWait
	}
	return 20 * time.Minute
}

func (s *Server) create(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Conv   string `json:"conv"`
		Input  string `json:"input"`
		Source string `json:"source"`
		Wait   bool   `json:"wait"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad JSON: " + err.Error()})
		return
	}
	if req.Conv == "" {
		req.Conv = "http"
	}
	// Only the Telegram bot may create tasks that are delivered to Telegram.
	if req.Source != "cli" {
		req.Source = "http"
	}
	id, err := s.D.Submit(r.Context(), Task{Conv: req.Conv, Source: req.Source, Input: req.Input})
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if req.Wait {
		s.respondWait(w, r, id)
		return
	}
	writeJSON(w, http.StatusAccepted, taskJSON{ID: id, Status: Queued})
}

func (s *Server) get(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad task id"})
		return
	}
	if r.URL.Query().Get("wait") != "" {
		s.respondWait(w, r, id)
		return
	}
	t, err := s.D.Repo.Get(r.Context(), id)
	switch {
	case err != nil:
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
	case t == nil:
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such task"})
	default:
		writeJSON(w, http.StatusOK, toJSON(*t))
	}
}

func (s *Server) respondWait(w http.ResponseWriter, r *http.Request, id int64) {
	ctx, cancel := context.WithTimeout(r.Context(), s.maxWait())
	defer cancel()
	t, err := s.D.Wait(ctx, id)
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, toJSON(t))
	case t.ID != 0: // still running when the wait ended
		writeJSON(w, http.StatusAccepted, toJSON(t))
	default:
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

// Client talks to the daemon's HTTP API (the CLI uses it with -remote).
type Client struct {
	BaseURL string
	Token   string
	HTTP    *http.Client
}

func NewClient(baseURL, token string) *Client {
	return &Client{BaseURL: strings.TrimRight(baseURL, "/"), Token: token, HTTP: &http.Client{Timeout: 25 * time.Minute}}
}

// Ask sends a message to the conversation and waits for the answer.
func (c *Client) Ask(ctx context.Context, conv, input string) (string, error) {
	body, _ := json.Marshal(map[string]any{"conv": conv, "input": input, "source": "cli", "wait": true})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/v1/tasks", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return "", fmt.Errorf("daemon is not reachable: %w", err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	var out struct {
		Status string `json:"status"`
		Result string `json:"result"`
		Error  string `json:"error"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return "", fmt.Errorf("daemon returned %d: %s", resp.StatusCode, strings.TrimSpace(string(data)))
	}
	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		return "", fmt.Errorf("daemon rejected the token (set ASSISTANT_API_TOKEN)")
	case resp.StatusCode >= 400:
		return "", fmt.Errorf("daemon: %s", out.Error)
	case out.Status == Failed:
		return "", fmt.Errorf("%s", out.Error)
	case out.Status != Done:
		return "", fmt.Errorf("the task is still %s; the daemon is busy", out.Status)
	}
	return out.Result, nil
}
