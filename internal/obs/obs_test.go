package obs

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

func TestNewID(t *testing.T) {
	a, b := NewID(16), NewID(16)
	if !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(a) {
		t.Fatalf("not a 32-char lowercase hex id: %q", a)
	}
	if a == b {
		t.Fatal("ids must differ")
	}
	if len(NewID(8)) != 16 {
		t.Fatal("NewID(8) must be 16 hex chars")
	}
}

func TestFileLoggerWritesJSONLinesAndAppends(t *testing.T) {
	path := filepath.Join(t.TempDir(), "logs", "a.jsonl") // the directory does not exist yet
	for i := 0; i < 2; i++ {
		l, c, err := NewFileLogger(path)
		if err != nil {
			t.Fatal(err)
		}
		l.Info("hello", "n", i, "ключ", "значение")
		c.Close()
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	n := 0
	for sc.Scan() {
		var rec map[string]any
		if err := json.Unmarshal(sc.Bytes(), &rec); err != nil {
			t.Fatalf("line is not JSON: %q", sc.Text())
		}
		if rec["msg"] != "hello" || rec["level"] != "INFO" || rec["ключ"] != "значение" || rec["time"] == nil {
			t.Fatalf("unexpected record: %v", rec)
		}
		n++
	}
	if n != 2 {
		t.Fatalf("expected 2 appended lines, got %d", n)
	}
}

func TestEmptyPathDiscards(t *testing.T) {
	l, c, err := NewFileLogger("")
	if err != nil || l == nil {
		t.Fatalf("%v %v", l, err)
	}
	l.Info("dropped")
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
}
