//go:build sqlite

// Needs the SQL driver: go get modernc.org/sqlite; go test -tags sqlite ./internal/skills/
package skills

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

func TestSQLStore(t *testing.T) {
	ctx := context.Background()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	defer db.Close()
	s, err := NewSQLStore(db)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_800_000_000, 0)

	r1, _ := s.AddReminder(ctx, Reminder{Conv: "telegram:1", Text: "later", Due: now.Add(time.Hour)})
	r2, _ := s.AddReminder(ctx, Reminder{Conv: "cli", Text: "now", Due: now.Add(-time.Minute)})
	due, err := s.DueReminders(ctx, now)
	if err != nil || len(due) != 1 || due[0].ID != r2 || due[0].Conv != "cli" || !due[0].Due.Equal(now.Add(-time.Minute)) {
		t.Fatalf("%+v %v", due, err)
	}
	s.MarkReminder(ctx, r2, Sent, 1)
	if due, _ := s.DueReminders(ctx, now); len(due) != 0 {
		t.Fatalf("%+v", due)
	}
	if ok, _ := s.CancelReminder(ctx, r1); !ok {
		t.Fatal("cancel")
	}
	if ok, _ := s.CancelReminder(ctx, r1); ok {
		t.Fatal("a cancelled reminder cannot be cancelled again")
	}
	if p, _ := s.PendingReminders(ctx); len(p) != 0 {
		t.Fatalf("%+v", p)
	}

	e1, _ := s.AddEvent(ctx, Event{Title: "Лекция", Start: now, End: now.Add(time.Hour), Notes: "ауд. 5"})
	s.AddEvent(ctx, Event{Title: "День", Start: now.Add(24 * time.Hour), End: now.Add(48 * time.Hour), AllDay: true})
	evs, err := s.Events(ctx, now.Add(-time.Hour), now.Add(30*time.Minute))
	if err != nil || len(evs) != 1 || evs[0].ID != e1 || evs[0].Notes != "ауд. 5" || evs[0].AllDay {
		t.Fatalf("%+v %v", evs, err)
	}
	if evs, _ := s.Events(ctx, now.Add(time.Hour), now.Add(2*time.Hour)); len(evs) != 0 {
		t.Fatalf("an event that ends exactly at the start of the range does not overlap: %+v", evs)
	}
	if evs, _ := s.Events(ctx, now, now.Add(72*time.Hour)); len(evs) != 2 || !evs[1].AllDay {
		t.Fatalf("%+v", evs)
	}
	if ok, _ := s.DeleteEvent(ctx, e1); !ok {
		t.Fatal("delete")
	}
	if ok, _ := s.DeleteEvent(ctx, e1); ok {
		t.Fatal("second delete")
	}
}
