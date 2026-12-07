//go:build sqlite

// These tests need the SQL driver, which is a separate dependency:
//
//	go get modernc.org/sqlite
//	go test -tags sqlite ./internal/memory/
package memory

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"assistant/internal/llm"
)

func openTest(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "sub", "a.db")
	s, err := OpenStore("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s, path
}

func TestStoreFactsRoundTrip(t *testing.T) {
	ctx := context.Background()
	s, _ := openTest(t)
	vec := Normalize([]float32{1, 2, 3})
	id, err := s.InsertFact(ctx, Fact{Text: "привет", Vec: vec, Model: "e1", Created: time.Unix(100, 0)})
	if err != nil {
		t.Fatal(err)
	}
	id2, _ := s.InsertFact(ctx, Fact{Text: "no vector", Created: time.Unix(200, 0)})
	facts, err := s.Facts(ctx)
	if err != nil || len(facts) != 2 {
		t.Fatalf("%v %v", facts, err)
	}
	if facts[0].ID != id || facts[0].Text != "привет" || facts[0].Model != "e1" || len(facts[0].Vec) != 3 || facts[0].Vec[2] != vec[2] {
		t.Fatalf("%+v", facts[0])
	}
	if facts[1].ID != id2 || facts[1].Vec != nil || facts[1].Model != "" {
		t.Fatalf("%+v", facts[1])
	}
	if err := s.SetEmbedding(ctx, id2, vec, "e1"); err != nil {
		t.Fatal(err)
	}
	if ok, _ := s.DeleteFact(ctx, id); !ok {
		t.Fatal("delete")
	}
	if ok, _ := s.DeleteFact(ctx, id); ok {
		t.Fatal("second delete must report false")
	}
	facts, _ = s.Facts(ctx)
	if len(facts) != 1 || facts[0].Vec == nil {
		t.Fatalf("%+v", facts)
	}
}

func TestStoreSessionsAndReopen(t *testing.T) {
	ctx := context.Background()
	s, path := openTest(t)
	if _, _, ok, err := s.LatestSession(ctx); ok || err != nil {
		t.Fatalf("empty store: %v %v", ok, err)
	}
	sys := llm.Message{Role: "system", Content: "sys"}
	s.SaveSession(ctx, "a", []llm.Message{sys, {Role: "user", Content: "first   question"}})
	s.SaveSession(ctx, "b", []llm.Message{sys, {Role: "user", Content: "second"}, {Role: "assistant", Content: "ok"}})
	s.SaveSession(ctx, "a", []llm.Message{sys, {Role: "user", Content: "first question"}, {Role: "assistant", Content: "answer"}})
	s.Close()

	s2, err := OpenStore("sqlite", path) // data survives a restart
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	id, msgs, ok, err := s2.LatestSession(ctx)
	if err != nil || !ok || id != "a" || len(msgs) != 2 || msgs[0].Role != "user" || msgs[1].Content != "answer" {
		t.Fatalf("%q %+v %v %v", id, msgs, ok, err)
	}
}
