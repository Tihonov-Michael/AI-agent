// Package skills holds the assistant's built-in abilities beyond files and
// shell: web search and fetch, reminders, a personal calendar and read access
// to external calendars (.ics).
package skills

import (
	"context"
	"database/sql"
	"time"
)

const (
	Pending   = "pending"
	Sent      = "sent"
	Failed    = "failed"
	Cancelled = "cancelled"
)

type Reminder struct {
	ID       int64
	Conv     string // conversation that created it
	Text     string
	Due      time.Time
	Status   string
	Attempts int
}

type Event struct {
	ID     int64
	Title  string
	Start  time.Time
	End    time.Time
	AllDay bool
	Notes  string
}

// Store keeps reminders and personal calendar events (SQLite in production).
type Store interface {
	AddReminder(ctx context.Context, r Reminder) (int64, error)
	PendingReminders(ctx context.Context) ([]Reminder, error)
	DueReminders(ctx context.Context, now time.Time) ([]Reminder, error)
	MarkReminder(ctx context.Context, id int64, status string, attempts int) error
	CancelReminder(ctx context.Context, id int64) (bool, error)

	AddEvent(ctx context.Context, e Event) (int64, error)
	// Events returns events that overlap [from, to), ordered by start.
	Events(ctx context.Context, from, to time.Time) ([]Event, error)
	DeleteEvent(ctx context.Context, id int64) (bool, error)
}

const Schema = `
CREATE TABLE IF NOT EXISTS reminders (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	conv       TEXT NOT NULL,
	text       TEXT NOT NULL,
	due_at     INTEGER NOT NULL,
	status     TEXT NOT NULL,
	attempts   INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS reminders_due ON reminders(status, due_at);
CREATE TABLE IF NOT EXISTS events (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	title      TEXT NOT NULL,
	start_at   INTEGER NOT NULL,
	end_at     INTEGER NOT NULL,
	all_day    INTEGER NOT NULL DEFAULT 0,
	notes      TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS events_start ON events(start_at);`

type SQLStore struct{ db *sql.DB }

func NewSQLStore(db *sql.DB) (*SQLStore, error) {
	if _, err := db.Exec(Schema); err != nil {
		return nil, err
	}
	return &SQLStore{db: db}, nil
}

func (s *SQLStore) AddReminder(ctx context.Context, r Reminder) (int64, error) {
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO reminders(conv, text, due_at, status, created_at) VALUES (?, ?, ?, ?, ?)`,
		r.Conv, r.Text, r.Due.Unix(), Pending, time.Now().Unix())
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (s *SQLStore) queryReminders(ctx context.Context, q string, args ...any) ([]Reminder, error) {
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Reminder
	for rows.Next() {
		var r Reminder
		var due int64
		if err := rows.Scan(&r.ID, &r.Conv, &r.Text, &due, &r.Status, &r.Attempts); err != nil {
			return nil, err
		}
		r.Due = time.Unix(due, 0)
		out = append(out, r)
	}
	return out, rows.Err()
}

const selectReminder = `SELECT id, conv, text, due_at, status, attempts FROM reminders`

func (s *SQLStore) PendingReminders(ctx context.Context) ([]Reminder, error) {
	return s.queryReminders(ctx, selectReminder+` WHERE status = 'pending' ORDER BY due_at, id`)
}

func (s *SQLStore) DueReminders(ctx context.Context, now time.Time) ([]Reminder, error) {
	return s.queryReminders(ctx, selectReminder+` WHERE status = 'pending' AND due_at <= ? ORDER BY due_at, id`, now.Unix())
}

func (s *SQLStore) MarkReminder(ctx context.Context, id int64, status string, attempts int) error {
	_, err := s.db.ExecContext(ctx, `UPDATE reminders SET status = ?, attempts = ? WHERE id = ?`, status, attempts, id)
	return err
}

func (s *SQLStore) CancelReminder(ctx context.Context, id int64) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE reminders SET status = 'cancelled' WHERE id = ? AND status = 'pending'`, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

func (s *SQLStore) AddEvent(ctx context.Context, e Event) (int64, error) {
	allDay := 0
	if e.AllDay {
		allDay = 1
	}
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO events(title, start_at, end_at, all_day, notes, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
		e.Title, e.Start.Unix(), e.End.Unix(), allDay, e.Notes, time.Now().Unix())
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (s *SQLStore) Events(ctx context.Context, from, to time.Time) ([]Event, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, title, start_at, end_at, all_day, notes FROM events
		 WHERE start_at < ? AND end_at > ? ORDER BY start_at, id`, to.Unix(), from.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var e Event
		var st, en, allDay int64
		if err := rows.Scan(&e.ID, &e.Title, &st, &en, &allDay, &e.Notes); err != nil {
			return nil, err
		}
		e.Start, e.End, e.AllDay = time.Unix(st, 0), time.Unix(en, 0), allDay != 0
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s *SQLStore) DeleteEvent(ctx context.Context, id int64) (bool, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM events WHERE id = ?`, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}
