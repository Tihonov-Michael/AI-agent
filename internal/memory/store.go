package memory

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"assistant/internal/llm"
)

// Schema is applied on every start; every statement is idempotent.
const Schema = `
CREATE TABLE IF NOT EXISTS sessions (
	id         TEXT PRIMARY KEY,
	title      TEXT NOT NULL DEFAULT '',
	updated_at INTEGER NOT NULL,
	messages   TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS sessions_updated ON sessions(updated_at);
CREATE TABLE IF NOT EXISTS conv_sessions (
	conv       TEXT PRIMARY KEY,
	session_id TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS facts (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	text       TEXT NOT NULL,
	embedding  BLOB,
	model      TEXT,
	created_at INTEGER NOT NULL
);`

// Store is the SQLite storage for facts and sessions. The SQL driver is not
// imported here: the program registers one (modernc.org/sqlite, name "sqlite").
type Store struct{ db *sql.DB }

// OpenStore opens (and creates) the database file.
func OpenStore(driver, path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	db, err := sql.Open(driver, path)
	if err != nil {
		return nil, err
	}
	// One connection: SQLite allows a single writer anyway, and the PRAGMAs
	// below are per connection.
	db.SetMaxOpenConns(1)
	for _, q := range []string{"PRAGMA busy_timeout = 5000", "PRAGMA journal_mode = WAL", Schema} {
		if _, err := db.Exec(q); err != nil {
			db.Close()
			return nil, fmt.Errorf("init database %s: %w", path, err)
		}
	}
	return &Store{db: db}, nil
}

func (s *Store) Close() error { return s.db.Close() }

// DB returns the shared database handle. Store owns and closes it.
func (s *Store) DB() *sql.DB { return s.db }

func (s *Store) InsertFact(ctx context.Context, f Fact) (int64, error) {
	var model any
	if f.Model != "" {
		model = f.Model
	}
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO facts(text, embedding, model, created_at) VALUES (?, ?, ?, ?)`,
		f.Text, EncodeVec(f.Vec), model, f.Created.Unix())
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (s *Store) Facts(ctx context.Context) ([]Fact, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, text, embedding, model, created_at FROM facts ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Fact
	for rows.Next() {
		var f Fact
		var blob []byte
		var model sql.NullString
		var ts int64
		if err := rows.Scan(&f.ID, &f.Text, &blob, &model, &ts); err != nil {
			return nil, err
		}
		if f.Vec, err = DecodeVec(blob); err != nil {
			return nil, fmt.Errorf("fact #%d: %w", f.ID, err)
		}
		f.Model, f.Created = model.String, time.Unix(ts, 0)
		out = append(out, f)
	}
	return out, rows.Err()
}

func (s *Store) DeleteFact(ctx context.Context, id int64) (bool, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM facts WHERE id = ?`, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

func (s *Store) SetEmbedding(ctx context.Context, id int64, vec []float32, model string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE facts SET embedding = ?, model = ? WHERE id = ?`, EncodeVec(vec), model, id)
	return err
}

// SaveSession stores a snapshot of the conversation (without the system
// message, which is rebuilt on every start).
func (s *Store) SaveSession(ctx context.Context, id string, msgs []llm.Message) error {
	if len(msgs) > 0 && msgs[0].Role == "system" {
		msgs = msgs[1:]
	}
	if len(msgs) == 0 {
		return nil
	}
	data, err := json.Marshal(msgs)
	if err != nil {
		return err
	}
	title := ""
	for _, m := range msgs {
		if m.Role == "user" {
			title = strings.Join(strings.Fields(m.Content), " ")
			if r := []rune(title); len(r) > 60 {
				title = string(r[:60]) + "..."
			}
			break
		}
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO sessions(id, title, updated_at, messages) VALUES (?, ?, ?, ?)
		 ON CONFLICT(id) DO UPDATE SET updated_at = excluded.updated_at, messages = excluded.messages`,
		id, title, time.Now().UnixNano(), string(data))
	return err
}

// LatestSession returns the most recently updated conversation.
func (s *Store) LatestSession(ctx context.Context) (id string, msgs []llm.Message, ok bool, err error) {
	var data string
	err = s.db.QueryRowContext(ctx, `SELECT id, messages FROM sessions ORDER BY updated_at DESC, rowid DESC LIMIT 1`).Scan(&id, &data)
	if err == sql.ErrNoRows {
		return "", nil, false, nil
	}
	if err != nil {
		return "", nil, false, err
	}
	if err := json.Unmarshal([]byte(data), &msgs); err != nil {
		return "", nil, false, fmt.Errorf("session %s is corrupt: %w", id, err)
	}
	return id, msgs, true, nil
}

// LoadSession loads the saved history for a session ID.
func (s *Store) LoadSession(ctx context.Context, id string) ([]llm.Message, bool, error) {
	var data string
	err := s.db.QueryRowContext(ctx, `SELECT messages FROM sessions WHERE id = ?`, id).Scan(&data)
	if err == sql.ErrNoRows {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	var msgs []llm.Message
	if err := json.Unmarshal([]byte(data), &msgs); err != nil {
		return nil, false, fmt.Errorf("session %s is corrupt: %w", id, err)
	}
	return msgs, true, nil
}

// ConvSession finds the session currently associated with a conversation.
func (s *Store) ConvSession(ctx context.Context, conv string) (string, bool, error) {
	var id string
	err := s.db.QueryRowContext(ctx, `SELECT session_id FROM conv_sessions WHERE conv = ?`, conv).Scan(&id)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	return id, err == nil, err
}

// SetConvSession associates a conversation with a session, which can be empty
// until its first message is saved.
func (s *Store) SetConvSession(ctx context.Context, conv, sessionID string) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO conv_sessions(conv, session_id) VALUES (?, ?)
		ON CONFLICT(conv) DO UPDATE SET session_id = excluded.session_id`, conv, sessionID)
	return err
}
