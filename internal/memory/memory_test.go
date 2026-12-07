package memory

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"assistant/internal/tools"
)

// memBackend is an in-memory Backend for tests.
type memBackend struct {
	mu    sync.Mutex
	facts []Fact
	next  int64
}

func (b *memBackend) InsertFact(_ context.Context, f Fact) (int64, error) {
	b.next++
	f.ID = b.next
	b.facts = append(b.facts, f)
	return f.ID, nil
}
func (b *memBackend) Facts(context.Context) ([]Fact, error) {
	return append([]Fact(nil), b.facts...), nil
}
func (b *memBackend) DeleteFact(_ context.Context, id int64) (bool, error) {
	for i, f := range b.facts {
		if f.ID == id {
			b.facts = append(b.facts[:i], b.facts[i+1:]...)
			return true, nil
		}
	}
	return false, nil
}
func (b *memBackend) SetEmbedding(_ context.Context, id int64, v []float32, model string) error {
	for i := range b.facts {
		if b.facts[i].ID == id {
			b.facts[i].Vec, b.facts[i].Model = v, model
		}
	}
	return nil
}

// topicEmbedder puts a text on one axis per topic word it contains.
type topicEmbedder struct {
	fail  bool
	model string
}

var topics = []string{"pizza", "dog", "python", "moscow"}

func (e *topicEmbedder) Name() string { return e.model }
func (e *topicEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	if e.fail {
		return nil, errors.New("embedding model is down")
	}
	out := make([][]float32, len(texts))
	for i, t := range texts {
		v := make([]float32, len(topics)+1)
		v[len(topics)] = 0.01 // never a zero vector
		for j, w := range topics {
			if strings.Contains(strings.ToLower(t), w) {
				v[j] = 1
			}
		}
		out[i] = v
	}
	return out, nil
}

func TestVectorRoundTripAndMath(t *testing.T) {
	v := []float32{1, -2.5, 0, 3.25}
	back, err := DecodeVec(EncodeVec(v))
	if err != nil || len(back) != 4 || back[1] != -2.5 || back[3] != 3.25 {
		t.Fatalf("%v %v", back, err)
	}
	if _, err := DecodeVec([]byte{1, 2, 3}); err == nil {
		t.Fatal("a truncated vector must be an error")
	}
	if got, err := DecodeVec(nil); got != nil || err != nil {
		t.Fatalf("nil blob: %v %v", got, err)
	}
	if c := Cosine([]float32{1, 0}, []float32{0, 1}); c != 0 {
		t.Fatalf("orthogonal: %v", c)
	}
	if c := Cosine(Normalize([]float32{3, 4}), []float32{0.6, 0.8}); c < 0.999 {
		t.Fatalf("same direction: %v", c)
	}
	if n := Normalize([]float32{0, 0}); n[0] != 0 {
		t.Fatal("zero vector must stay zero")
	}
}

func TestRememberAndRecallByMeaning(t *testing.T) {
	ctx := context.Background()
	m := &Memory{B: &memBackend{}, Emb: &topicEmbedder{model: "e1"}}
	for _, s := range []string{"The user loves pizza", "The user has a dog named Rex", "The user writes Python"} {
		if r, err := m.Remember(ctx, s); err != nil || !r.Indexed || r.Duplicate {
			t.Fatalf("%q: %+v %v", s, r, err)
		}
	}
	hits, mode, err := m.Recall(ctx, "which food does he like: pizza?", 2)
	if err != nil || mode != "vector" || len(hits) != 2 {
		t.Fatalf("%v %q %v", hits, mode, err)
	}
	if !strings.Contains(hits[0].Text, "pizza") || hits[0].Score <= hits[1].Score {
		t.Fatalf("wrong ranking: %+v", hits)
	}
}

func TestDuplicatesAreNotStored(t *testing.T) {
	ctx := context.Background()
	b := &memBackend{}
	m := &Memory{B: b, Emb: &topicEmbedder{model: "e1"}}
	first, _ := m.Remember(ctx, "The user loves pizza")
	same, _ := m.Remember(ctx, "  the user LOVES pizza ")
	similar, _ := m.Remember(ctx, "Pizza is his favourite food") // same vector → near-duplicate
	if !same.Duplicate || !similar.Duplicate || same.Fact.ID != first.Fact.ID || similar.Fact.ID != first.Fact.ID {
		t.Fatalf("%+v %+v", same, similar)
	}
	if len(b.facts) != 1 {
		t.Fatalf("stored %d facts", len(b.facts))
	}
}

func TestRememberValidation(t *testing.T) {
	m := &Memory{B: &memBackend{}}
	if _, err := m.Remember(context.Background(), "   "); err == nil {
		t.Fatal("empty text")
	}
	if _, err := m.Remember(context.Background(), strings.Repeat("x", 2001)); err == nil {
		t.Fatal("too long")
	}
	if _, _, err := m.Recall(context.Background(), " ", 3); err == nil {
		t.Fatal("empty query")
	}
}

func TestKeywordFallbackAndReindex(t *testing.T) {
	ctx := context.Background()
	b := &memBackend{}
	emb := &topicEmbedder{model: "e1", fail: true}
	m := &Memory{B: b, Emb: emb}

	r, err := m.Remember(ctx, "Пользователь живёт в Москве, moscow")
	if err != nil || r.Indexed || r.IndexErr == "" {
		t.Fatalf("a fact must be saved even when embedding fails: %+v %v", r, err)
	}
	m.Remember(ctx, "The user writes Python")

	hits, mode, err := m.Recall(ctx, "где он живёт в Москве", 5)
	if err != nil || mode != "keyword" || len(hits) == 0 || !strings.Contains(hits[0].Text, "Москве") {
		t.Fatalf("keyword fallback: %v %q %v", hits, mode, err)
	}

	emb.fail = false
	n, err := m.Reindex(ctx)
	if err != nil || n != 2 {
		t.Fatalf("reindex: %d %v", n, err)
	}
	hits, mode, _ = m.Recall(ctx, "python", 1)
	if mode != "vector" || len(hits) != 1 || !strings.Contains(hits[0].Text, "Python") {
		t.Fatalf("after reindex: %v %q", hits, mode)
	}
	if n, _ := m.Reindex(ctx); n != 0 {
		t.Fatalf("second reindex should have nothing to do, did %d", n)
	}
}

func TestVectorsOfOtherModelsAreIgnoredUntilReindexed(t *testing.T) {
	ctx := context.Background()
	b := &memBackend{}
	m := &Memory{B: b, Emb: &topicEmbedder{model: "old"}}
	m.Remember(ctx, "The user has a dog")
	m.Emb = &topicEmbedder{model: "new"}
	if hits, _, _ := m.Recall(ctx, "dog", 3); len(hits) != 0 {
		t.Fatalf("vectors from another model must not be compared: %v", hits)
	}
	if n, err := m.Reindex(ctx); err != nil || n != 1 {
		t.Fatalf("%d %v", n, err)
	}
	if hits, _, _ := m.Recall(ctx, "dog", 3); len(hits) != 1 {
		t.Fatalf("after reindex: %v", hits)
	}
}

func TestToolsEndToEnd(t *testing.T) {
	m := &Memory{B: &memBackend{}, Emb: &topicEmbedder{model: "e1"}}
	reg := tools.NewRegistry()
	RegisterTools(reg, m)

	out := reg.Execute(context.Background(), "remember", `{"text":"The user loves pizza"}`)
	if !strings.Contains(out, "remembered as #1") {
		t.Fatal(out)
	}
	if out := reg.Execute(context.Background(), "remember", `{"text":"The user loves pizza"}`); !strings.Contains(out, "already remembered") {
		t.Fatal(out)
	}
	out = reg.Execute(context.Background(), "recall", `{"query":"pizza"}`)
	if !strings.Contains(out, "#1") || !strings.Contains(out, "vector") {
		t.Fatal(out)
	}
	if out := reg.Execute(context.Background(), "forget", `{"id":1}`); !strings.Contains(out, "forgot #1") {
		t.Fatal(out)
	}
	if out := reg.Execute(context.Background(), "forget", `{"id":1}`); !strings.Contains(out, "no fact #1") {
		t.Fatal(out)
	}
	if out := reg.Execute(context.Background(), "recall", `{"query":"pizza"}`); !strings.Contains(out, "nothing found") {
		t.Fatal(out)
	}
	if out := reg.Execute(context.Background(), "remember", `{"text":""}`); !strings.Contains(strings.ToLower(out), "error") {
		t.Fatalf("an empty fact must be reported as an error: %s", out)
	}
}
