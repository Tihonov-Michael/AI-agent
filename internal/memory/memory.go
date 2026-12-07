// Package memory is the assistant's long-term memory: short facts the user
// wants remembered, found again by meaning (embeddings + cosine similarity) or,
// when no embedding model is available, by keywords. Sessions (short-term
// memory that survives restarts) live in the same SQLite file, see store.go.
package memory

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
	"unicode"

	"assistant/internal/tools"
)

// Fact is one remembered statement.
type Fact struct {
	ID      int64
	Text    string
	Vec     []float32 // nil = not indexed yet
	Model   string    // embedding model that produced Vec
	Created time.Time
}

// Hit is a search result.
type Hit struct {
	Fact
	Score float64 // cosine similarity, or share of matched keywords
}

// Backend is the storage a Memory works on (SQLite in production).
type Backend interface {
	InsertFact(ctx context.Context, f Fact) (int64, error)
	Facts(ctx context.Context) ([]Fact, error)
	DeleteFact(ctx context.Context, id int64) (bool, error)
	SetEmbedding(ctx context.Context, id int64, vec []float32, model string) error
}

// Embedder turns texts into vectors.
type Embedder interface {
	Embed(ctx context.Context, texts []string) ([][]float32, error)
	Name() string
}

// DuplicateThreshold: a new fact this similar to an existing one is not stored.
const DuplicateThreshold = 0.93

type Memory struct {
	B   Backend
	Emb Embedder // may be nil: then only keyword search works
}

// RememberResult describes what Remember did.
type RememberResult struct {
	Fact      Fact
	Duplicate bool   // an equivalent fact already existed (Fact is that one)
	Indexed   bool   // the fact has an embedding
	IndexErr  string // why it has none
}

func (m *Memory) Remember(ctx context.Context, text string) (RememberResult, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return RememberResult{}, errors.New("text is empty")
	}
	if len(text) > 2000 {
		return RememberResult{}, errors.New("text is too long (max 2000 bytes); store one short fact at a time")
	}
	all, err := m.B.Facts(ctx)
	if err != nil {
		return RememberResult{}, err
	}
	for _, f := range all {
		if strings.EqualFold(f.Text, text) {
			return RememberResult{Fact: f, Duplicate: true, Indexed: f.Vec != nil}, nil
		}
	}
	f := Fact{Text: text, Created: time.Now()}
	res := RememberResult{}
	if m.Emb != nil {
		vecs, err := m.Emb.Embed(ctx, []string{text})
		if err != nil {
			res.IndexErr = err.Error()
		} else {
			f.Vec, f.Model = Normalize(vecs[0]), m.Emb.Name()
			res.Indexed = true
			for _, old := range all {
				if old.Model == f.Model && len(old.Vec) == len(f.Vec) && Cosine(old.Vec, f.Vec) >= DuplicateThreshold {
					return RememberResult{Fact: old, Duplicate: true, Indexed: true}, nil
				}
			}
		}
	} else {
		res.IndexErr = "no embedding model configured"
	}
	id, err := m.B.InsertFact(ctx, f)
	if err != nil {
		return RememberResult{}, err
	}
	f.ID = id
	res.Fact = f
	return res, nil
}

// Recall returns up to k facts most relevant to the query. mode says how they
// were found: "vector" or "keyword" (the fallback when embedding fails).
func (m *Memory) Recall(ctx context.Context, query string, k int) (hits []Hit, mode string, err error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, "", errors.New("query is empty")
	}
	if k <= 0 {
		k = 5
	}
	all, err := m.B.Facts(ctx)
	if err != nil {
		return nil, "", err
	}
	if m.Emb != nil {
		if vecs, eerr := m.Emb.Embed(ctx, []string{query}); eerr == nil {
			q := Normalize(vecs[0])
			for _, f := range all {
				if f.Model == m.Emb.Name() && len(f.Vec) == len(q) {
					hits = append(hits, Hit{Fact: f, Score: Cosine(f.Vec, q)})
				}
			}
			return top(hits, k), "vector", nil
		}
	}
	for _, f := range all {
		if s := keywordScore(query, f.Text); s > 0 {
			hits = append(hits, Hit{Fact: f, Score: s})
		}
	}
	return top(hits, k), "keyword", nil
}

func top(hits []Hit, k int) []Hit {
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].Score > hits[j].Score })
	if len(hits) > k {
		hits = hits[:k]
	}
	return hits
}

func (m *Memory) Forget(ctx context.Context, id int64) (bool, error) { return m.B.DeleteFact(ctx, id) }

func (m *Memory) List(ctx context.Context) ([]Fact, error) { return m.B.Facts(ctx) }

// Reindex embeds every fact that has no vector from the current model (for
// example facts saved while the embedding model was unavailable). Returns the
// number of facts indexed.
func (m *Memory) Reindex(ctx context.Context) (int, error) {
	if m.Emb == nil {
		return 0, errors.New("no embedding model configured")
	}
	all, err := m.B.Facts(ctx)
	if err != nil {
		return 0, err
	}
	var todo []Fact
	for _, f := range all {
		if f.Vec == nil || f.Model != m.Emb.Name() {
			todo = append(todo, f)
		}
	}
	done := 0
	for i := 0; i < len(todo); i += 16 {
		batch := todo[i:min(i+16, len(todo))]
		texts := make([]string, len(batch))
		for j, f := range batch {
			texts[j] = f.Text
		}
		vecs, err := m.Emb.Embed(ctx, texts)
		if err != nil {
			return done, err
		}
		for j, f := range batch {
			if err := m.B.SetEmbedding(ctx, f.ID, Normalize(vecs[j]), m.Emb.Name()); err != nil {
				return done, err
			}
			done++
		}
	}
	return done, nil
}

// Normalize scales a vector to unit length, so cosine similarity is a dot product.
func Normalize(v []float32) []float32 {
	var s float64
	for _, x := range v {
		s += float64(x) * float64(x)
	}
	out := make([]float32, len(v))
	if s == 0 {
		return out
	}
	inv := float32(1 / math.Sqrt(s))
	for i, x := range v {
		out[i] = x * inv
	}
	return out
}

// Cosine is the cosine similarity of two vectors of equal length.
func Cosine(a, b []float32) float64 {
	var dot, na, nb float64
	for i := range a {
		dot += float64(a[i]) * float64(b[i])
		na += float64(a[i]) * float64(a[i])
		nb += float64(b[i]) * float64(b[i])
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / (math.Sqrt(na) * math.Sqrt(nb))
}

// EncodeVec stores a vector as little-endian float32 bytes.
func EncodeVec(v []float32) []byte {
	if v == nil {
		return nil
	}
	b := make([]byte, 4*len(v))
	for i, x := range v {
		binary.LittleEndian.PutUint32(b[i*4:], math.Float32bits(x))
	}
	return b
}

func DecodeVec(b []byte) ([]float32, error) {
	if len(b)%4 != 0 {
		return nil, fmt.Errorf("corrupt vector: %d bytes", len(b))
	}
	if len(b) == 0 {
		return nil, nil
	}
	v := make([]float32, len(b)/4)
	for i := range v {
		v[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[i*4:]))
	}
	return v, nil
}

// keywordScore is the share of query words found in the text. A word matches
// by its first 5 letters, a crude stemmer that helps with Russian endings.
func keywordScore(query, text string) float64 {
	text = strings.ToLower(text)
	words := strings.FieldsFunc(strings.ToLower(query), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	total, hit := 0, 0
	for _, w := range words {
		r := []rune(w)
		if len(r) < 3 {
			continue
		}
		total++
		if strings.Contains(text, string(r[:min(len(r), 5)])) {
			hit++
		}
	}
	if total == 0 {
		return 0
	}
	return float64(hit) / float64(total)
}

// RegisterTools adds remember, recall and forget to the registry.
func RegisterTools(reg *tools.Registry, m *Memory) {
	reg.Register("remember",
		"Save one short fact about the user, their preferences, plans or people around them to long-term memory, so it is available in future conversations. Write it as a self-contained sentence.",
		`{"type":"object","properties":{"text":{"type":"string","description":"The fact, one self-contained sentence"}},"required":["text"]}`,
		func(ctx context.Context, args json.RawMessage) (string, error) {
			var a struct{ Text string }
			if err := json.Unmarshal(args, &a); err != nil {
				return "", err
			}
			r, err := m.Remember(ctx, a.Text)
			if err != nil {
				return "", err
			}
			switch {
			case r.Duplicate:
				return fmt.Sprintf("already remembered as #%d: %s", r.Fact.ID, r.Fact.Text), nil
			case r.Indexed:
				return fmt.Sprintf("remembered as #%d", r.Fact.ID), nil
			default:
				return fmt.Sprintf("remembered as #%d (saved without semantic index: %s; keyword search still works)", r.Fact.ID, r.IndexErr), nil
			}
		})

	reg.Register("recall",
		"Search long-term memory for facts relevant to a query. Use it when the user refers to something from earlier, or when personal context would help with the task.",
		`{"type":"object","properties":{"query":{"type":"string","description":"What to look for, in natural language"},"limit":{"type":"integer","description":"Max results, default 5"}},"required":["query"]}`,
		func(ctx context.Context, args json.RawMessage) (string, error) {
			var a struct {
				Query string
				Limit int
			}
			if err := json.Unmarshal(args, &a); err != nil {
				return "", err
			}
			hits, mode, err := m.Recall(ctx, a.Query, a.Limit)
			if err != nil {
				return "", err
			}
			if len(hits) == 0 {
				return "nothing found in memory (search mode: " + mode + ")", nil
			}
			var b strings.Builder
			fmt.Fprintf(&b, "search mode: %s; higher score = closer match, low scores may be irrelevant\n", mode)
			for _, h := range hits {
				fmt.Fprintf(&b, "#%d [%.2f, %s] %s\n", h.ID, h.Score, h.Created.Format("2006-01-02"), h.Text)
			}
			return b.String(), nil
		})

	reg.Register("forget",
		"Delete a fact from long-term memory by its number (shown by recall).",
		`{"type":"object","properties":{"id":{"type":"integer"}},"required":["id"]}`,
		func(ctx context.Context, args json.RawMessage) (string, error) {
			var a struct{ ID int64 }
			if err := json.Unmarshal(args, &a); err != nil {
				return "", err
			}
			ok, err := m.Forget(ctx, a.ID)
			if err != nil {
				return "", err
			}
			if !ok {
				return fmt.Sprintf("no fact #%d", a.ID), nil
			}
			return fmt.Sprintf("forgot #%d", a.ID), nil
		})
}
