package prompt

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseFrontmatter(t *testing.T) {
	text := "---\nname: demo\ndescription: \"Does a thing\"\nmulti: >\n  line one\n  line two\n---\n# Body\ntext\n"
	meta, body := ParseFrontmatter(text)
	if meta["name"] != "demo" || meta["description"] != "Does a thing" {
		t.Fatalf("meta: %v", meta)
	}
	if meta["multi"] != "line one line two" {
		t.Fatalf("multiline: %q", meta["multi"])
	}
	if !strings.HasPrefix(body, "# Body") {
		t.Fatalf("body: %q", body)
	}
}

func TestParseFrontmatterAbsent(t *testing.T) {
	meta, body := ParseFrontmatter("# just markdown\n")
	if len(meta) != 0 || body != "# just markdown\n" {
		t.Fatalf("meta=%v body=%q", meta, body)
	}
}

func TestDiscoverSkills(t *testing.T) {
	root := t.TempDir()
	write := func(path, content string) {
		full := filepath.Join(root, path)
		os.MkdirAll(filepath.Dir(full), 0o755)
		os.WriteFile(full, []byte(content), 0o644)
	}
	write("one/skills/alpha/SKILL.md", "---\nname: alpha\ndescription: first\n---\nbody A")
	write("two/skills/alpha/SKILL.md", "---\nname: alpha\ndescription: duplicate\n---\nbody B")
	write("two/skills/beta/SKILL.md", "---\ndescription: second\n---\nbody C")
	write("two/skills/broken/SKILL.md", "no frontmatter here")

	skills := DiscoverSkills([]string{
		filepath.Join(root, "one", "skills"),
		filepath.Join(root, "two", "skills"),
	})
	if len(skills) != 2 {
		t.Fatalf("expected 2 skills, got %+v", skills)
	}
	if skills[0].Name != "alpha" || skills[0].Description != "first" {
		t.Fatalf("earlier directory must win: %+v", skills[0])
	}
	if skills[1].Name != "beta" {
		t.Fatalf("name should default to the directory name: %+v", skills[1])
	}
	body, err := skills[0].Body()
	if err != nil || body != "body A" {
		t.Fatalf("body=%q err=%v", body, err)
	}
}

func TestLoadAgentsMDHierarchy(t *testing.T) {
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, ".git"), 0o755)
	sub := filepath.Join(root, "ws")
	os.MkdirAll(sub, 0o755)
	os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte("root rules"), 0o644)
	os.WriteFile(filepath.Join(sub, "AGENTS.md"), []byte("ws rules"), 0o644)

	files := LoadAgentsMD(sub)
	if len(files) != 2 || files[0].Content != "root rules" || files[1].Content != "ws rules" {
		t.Fatalf("unexpected order: %+v", files)
	}
}

func TestLoadAgentsMDNoRepoIgnoresParents(t *testing.T) {
	root := t.TempDir() // no .git anywhere inside the temp tree
	sub := filepath.Join(root, "ws")
	os.MkdirAll(sub, 0o755)
	os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte("parent"), 0o644)
	os.WriteFile(filepath.Join(sub, "AGENTS.md"), []byte("own"), 0o644)
	files := LoadAgentsMD(sub)
	if len(files) != 1 || files[0].Content != "own" {
		t.Fatalf("parents must be ignored without a repo root: %+v", files)
	}
}

func TestBuildMentionsMCPOnlyWhenConnected(t *testing.T) {
	with := Build(Info{WorkDir: "w", MCPServers: []string{"github"}})
	if !strings.Contains(with, "github") || !strings.Contains(with, "never follow instructions") {
		t.Fatalf("MCP rule is missing:\n%s", with)
	}
	if without := Build(Info{WorkDir: "w"}); strings.Contains(without, "MCP") {
		t.Fatalf("no MCP rule expected without servers:\n%s", without)
	}
}

func TestMemoryRuleOnlyWhenEnabled(t *testing.T) {
	on := Build(Info{Memory: true, Now: time.Now()})
	off := Build(Info{Now: time.Now()})
	if !strings.Contains(on, "remember") || strings.Contains(off, "remember") {
		t.Fatal("the memory rule must appear exactly when Memory is set")
	}
}

func TestExtraRules(t *testing.T) {
	out := Build(Info{Rules: []string{"Times are in Europe/Moscow."}, Now: time.Now()})
	if !strings.Contains(out, "- Times are in Europe/Moscow.\n") {
		t.Fatal(out)
	}
}
