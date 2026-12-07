package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func setup(t *testing.T) (*Registry, string) {
	t.Helper()
	dir := t.TempDir()
	p, err := NewPaths(dir)
	if err != nil {
		t.Fatal(err)
	}
	reg := NewRegistry()
	RegisterFS(reg, p)
	return reg, p.WorkDir
}

func TestWriteReadEdit(t *testing.T) {
	reg, dir := setup(t)
	ctx := context.Background()

	out := reg.Execute(ctx, "write_file", `{"path":"a/b.txt","content":"one\ntwo\nthree\n"}`)
	if strings.HasPrefix(out, "error") {
		t.Fatal(out)
	}
	out = reg.Execute(ctx, "read_file", `{"path":"a/b.txt"}`)
	if !strings.Contains(out, "     2\ttwo") {
		t.Fatalf("unexpected read output: %q", out)
	}
	out = reg.Execute(ctx, "edit_file", `{"path":"a/b.txt","old_string":"two","new_string":"2"}`)
	if strings.HasPrefix(out, "error") {
		t.Fatal(out)
	}
	data, _ := os.ReadFile(filepath.Join(dir, "a", "b.txt"))
	if string(data) != "one\n2\nthree\n" {
		t.Fatalf("file content: %q", data)
	}
}

func TestEditAmbiguousAndMissing(t *testing.T) {
	reg, _ := setup(t)
	ctx := context.Background()
	reg.Execute(ctx, "write_file", `{"path":"f.txt","content":"x x"}`)
	if out := reg.Execute(ctx, "edit_file", `{"path":"f.txt","old_string":"x","new_string":"y"}`); !strings.Contains(out, "2 times") {
		t.Fatalf("expected ambiguity error, got %q", out)
	}
	if out := reg.Execute(ctx, "edit_file", `{"path":"f.txt","old_string":"zzz","new_string":"y"}`); !strings.Contains(out, "not found") {
		t.Fatalf("expected not-found error, got %q", out)
	}
	if out := reg.Execute(ctx, "edit_file", `{"path":"f.txt","old_string":"x","new_string":"y","replace_all":true}`); strings.HasPrefix(out, "error") {
		t.Fatal(out)
	}
}

func TestEditCRLF(t *testing.T) {
	reg, dir := setup(t)
	ctx := context.Background()
	os.WriteFile(filepath.Join(dir, "w.txt"), []byte("a\r\nb\r\nc\r\n"), 0o644)
	out := reg.Execute(ctx, "edit_file", `{"path":"w.txt","old_string":"a\nb","new_string":"A\nB"}`)
	if strings.HasPrefix(out, "error") {
		t.Fatal(out)
	}
	data, _ := os.ReadFile(filepath.Join(dir, "w.txt"))
	if string(data) != "A\r\nB\r\nc\r\n" {
		t.Fatalf("CRLF not preserved: %q", data)
	}
}

func TestPathEscapeBlocked(t *testing.T) {
	reg, _ := setup(t)
	ctx := context.Background()
	for _, path := range []string{"../outside.txt", "a/../../outside.txt"} {
		out := reg.Execute(ctx, "write_file", `{"path":"`+path+`","content":"x"}`)
		if !strings.Contains(out, "outside") {
			t.Fatalf("path %q was not blocked: %q", path, out)
		}
	}
}

func TestSymlinkEscapeBlocked(t *testing.T) {
	reg, dir := setup(t)
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(dir, "link")); err != nil {
		t.Skip("symlinks not available:", err)
	}
	out := reg.Execute(context.Background(), "write_file", `{"path":"link/x.txt","content":"x"}`)
	if !strings.Contains(out, "outside") {
		t.Fatalf("symlink escape was not blocked: %q", out)
	}
}

func TestListDirTree(t *testing.T) {
	reg, dir := setup(t)
	os.MkdirAll(filepath.Join(dir, "src", "pkg"), 0o755)
	os.MkdirAll(filepath.Join(dir, ".git"), 0o755)
	os.WriteFile(filepath.Join(dir, "src", "pkg", "x.go"), nil, 0o644)
	out := reg.Execute(context.Background(), "list_dir", `{"depth":3}`)
	if !strings.Contains(out, "src/") || !strings.Contains(out, "x.go") {
		t.Fatalf("tree is missing entries: %q", out)
	}
	if strings.Contains(out, ".git") {
		t.Fatalf(".git must be skipped: %q", out)
	}
}

func TestMountMapping(t *testing.T) {
	dir := t.TempDir()
	p, _ := NewPaths(dir)
	p.Mount = "/workspace"
	got, err := p.Resolve("/workspace/a.txt", true)
	if err != nil || got != filepath.Join(p.WorkDir, "a.txt") {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestShell(t *testing.T) {
	reg := NewRegistry()
	RegisterShell(reg, ShellConfig{WorkDir: t.TempDir()})
	out := reg.Execute(context.Background(), "shell", `{"command":"echo hello"}`)
	if !strings.Contains(out, "hello") {
		t.Fatalf("unexpected output: %q", out)
	}
}

func TestTruncate(t *testing.T) {
	s := strings.Repeat("ы", 5000)
	out := Truncate(s, 1000)
	if len(out) > 1100 || !strings.Contains(out, "truncated") {
		t.Fatalf("bad truncation, len=%d", len(out))
	}
}
