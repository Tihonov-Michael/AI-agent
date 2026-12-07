//go:build sqlite

package daemon

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"
)

func TestSQLRepoClaimRules(t *testing.T) {
	ctx := context.Background()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	defer db.Close()
	r, err := NewSQLRepo(db)
	if err != nil {
		t.Fatal(err)
	}
	a1, _ := r.Enqueue(ctx, Task{Conv: "a", Source: "http", Input: "a1"})
	a2, _ := r.Enqueue(ctx, Task{Conv: "a", Source: "http", Input: "a2"})
	b1, _ := r.Enqueue(ctx, Task{Conv: "b", Source: "telegram", ReplyTo: "42", Input: "b1"})

	first, err := r.Claim(ctx)
	if err != nil || first == nil || first.ID != a1 || first.Status != Running {
		t.Fatalf("%+v %v", first, err)
	}
	second, _ := r.Claim(ctx) // "a" is busy, so the next one is b1
	if second == nil || second.ID != b1 || second.ReplyTo != "42" {
		t.Fatalf("%+v", second)
	}
	if third, _ := r.Claim(ctx); third != nil {
		t.Fatalf("a2 must wait for a1: %+v", third)
	}
	if err := r.Finish(ctx, a1, "answer", ""); err != nil {
		t.Fatal(err)
	}
	third, _ := r.Claim(ctx)
	if third == nil || third.ID != a2 {
		t.Fatalf("%+v", third)
	}
	got, _ := r.Get(ctx, a1)
	if got.Status != Done || got.Result != "answer" || got.Finished.IsZero() {
		t.Fatalf("%+v", got)
	}
	if none, _ := r.Get(ctx, 999); none != nil {
		t.Fatal("unknown id must give nil")
	}
	n, _ := r.FailRunning(ctx, "restart")
	if n != 2 {
		t.Fatalf("failed %d running tasks", n)
	}
}
