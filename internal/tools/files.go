package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const maxReadBytes = 5 << 20

var skipDirs = map[string]bool{
	".git": true, "node_modules": true, ".venv": true, "__pycache__": true, ".idea": true,
}

// RegisterFS adds read_file, write_file, edit_file and list_dir.
func RegisterFS(reg *Registry, p *Paths) {
	reg.Register("read_file",
		"Read a text file. Returns numbered lines. Long files are paged: use offset and limit.",
		`{"type":"object","properties":{
			"path":{"type":"string","description":"File path, relative to the working directory"},
			"offset":{"type":"integer","description":"1-based line to start from (default 1)"},
			"limit":{"type":"integer","description":"Max number of lines (default 2000)"}},
		"required":["path"]}`,
		func(ctx context.Context, args json.RawMessage) (string, error) {
			var a struct {
				Path   string `json:"path"`
				Offset int    `json:"offset"`
				Limit  int    `json:"limit"`
			}
			if err := decode(args, &a); err != nil {
				return "", err
			}
			full, err := p.Resolve(a.Path, false)
			if err != nil {
				return "", err
			}
			info, err := os.Stat(full)
			if err != nil {
				return "", err
			}
			if info.IsDir() {
				return "", errors.New("this is a directory, use list_dir")
			}
			if info.Size() > maxReadBytes {
				return "", fmt.Errorf("file is too large (%d bytes)", info.Size())
			}
			data, err := os.ReadFile(full)
			if err != nil {
				return "", err
			}
			if bytes.IndexByte(data[:min(len(data), 8000)], 0) >= 0 {
				return "", errors.New("file looks binary")
			}
			lines := strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
			if len(lines) > 0 && lines[len(lines)-1] == "" {
				lines = lines[:len(lines)-1]
			}
			if len(lines) == 0 {
				return "(empty file)", nil
			}
			offset := a.Offset
			if offset < 1 {
				offset = 1
			}
			limit := a.Limit
			if limit < 1 {
				limit = 2000
			}
			start := offset - 1
			if start >= len(lines) {
				return "", fmt.Errorf("offset %d is beyond the end of the file (%d lines)", offset, len(lines))
			}
			end := min(start+limit, len(lines))
			var b strings.Builder
			for i := start; i < end; i++ {
				line := lines[i]
				if len(line) > 2000 {
					line = strings.ToValidUTF8(line[:2000], "") + "...[line truncated]"
				}
				fmt.Fprintf(&b, "%6d\t%s\n", i+1, line)
			}
			if end < len(lines) {
				fmt.Fprintf(&b, "[showing lines %d-%d of %d; pass offset=%d to continue]\n", start+1, end, len(lines), end+1)
			}
			return b.String(), nil
		})

	reg.Register("write_file",
		"Create a file or fully overwrite an existing one. Parent directories are created. For small changes to an existing file prefer edit_file.",
		`{"type":"object","properties":{
			"path":{"type":"string"},
			"content":{"type":"string","description":"Full file content"}},
		"required":["path","content"]}`,
		func(ctx context.Context, args json.RawMessage) (string, error) {
			var a struct {
				Path    string `json:"path"`
				Content string `json:"content"`
			}
			if err := decode(args, &a); err != nil {
				return "", err
			}
			full, err := p.Resolve(a.Path, true)
			if err != nil {
				return "", err
			}
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				return "", err
			}
			if err := os.WriteFile(full, []byte(a.Content), 0o644); err != nil {
				return "", err
			}
			return fmt.Sprintf("wrote %d bytes to %s", len(a.Content), p.Display(full)), nil
		})

	reg.Register("edit_file",
		"Replace an exact piece of text in an existing file. old_string must match exactly once (include enough surrounding lines to make it unique) unless replace_all is true. Read the file first.",
		`{"type":"object","properties":{
			"path":{"type":"string"},
			"old_string":{"type":"string","description":"Exact text to replace"},
			"new_string":{"type":"string","description":"Replacement text"},
			"replace_all":{"type":"boolean","description":"Replace every occurrence"}},
		"required":["path","old_string","new_string"]}`,
		func(ctx context.Context, args json.RawMessage) (string, error) {
			var a struct {
				Path       string `json:"path"`
				OldString  string `json:"old_string"`
				NewString  string `json:"new_string"`
				ReplaceAll bool   `json:"replace_all"`
			}
			if err := decode(args, &a); err != nil {
				return "", err
			}
			full, err := p.Resolve(a.Path, true)
			if err != nil {
				return "", err
			}
			info, err := os.Stat(full)
			if err != nil {
				return "", err
			}
			data, err := os.ReadFile(full)
			if err != nil {
				return "", err
			}
			content := string(data)
			oldS, newS := a.OldString, a.NewString
			if oldS == "" {
				return "", errors.New("old_string must not be empty (use write_file to create files)")
			}
			if oldS == newS {
				return "", errors.New("old_string and new_string are identical")
			}
			// Files with Windows line endings: the model writes \n.
			if strings.Contains(content, "\r\n") && !strings.Contains(oldS, "\r\n") {
				oldS = strings.ReplaceAll(oldS, "\n", "\r\n")
				newS = strings.ReplaceAll(newS, "\n", "\r\n")
			}
			n := strings.Count(content, oldS)
			switch {
			case n == 0:
				return "", errors.New("old_string not found in the file (check whitespace and re-read the file)")
			case n > 1 && !a.ReplaceAll:
				return "", fmt.Errorf("old_string found %d times; add more context or set replace_all", n)
			}
			content = strings.ReplaceAll(content, oldS, newS)
			if err := os.WriteFile(full, []byte(content), info.Mode().Perm()); err != nil {
				return "", err
			}
			return fmt.Sprintf("edited %s (%d replacement(s))", p.Display(full), n), nil
		})

	reg.Register("list_dir",
		"Show a directory as a tree. Directories end with '/'. Use depth to look deeper (default 2, max 6).",
		`{"type":"object","properties":{
			"path":{"type":"string","description":"Directory, default is the working directory"},
			"depth":{"type":"integer","description":"How many levels to show (default 2)"}}}`,
		func(ctx context.Context, args json.RawMessage) (string, error) {
			var a struct {
				Path  string `json:"path"`
				Depth int    `json:"depth"`
			}
			if err := decode(args, &a); err != nil {
				return "", err
			}
			full, err := p.Resolve(a.Path, false)
			if err != nil {
				return "", err
			}
			info, err := os.Stat(full)
			if err != nil {
				return "", err
			}
			if !info.IsDir() {
				return "", errors.New("not a directory")
			}
			depth := a.Depth
			if depth < 1 {
				depth = 2
			}
			depth = min(depth, 6)
			const limit = 500
			var b strings.Builder
			fmt.Fprintf(&b, "%s/\n", p.Display(full))
			count := 0
			walkTree(&b, full, 1, depth, &count, limit)
			if count >= limit {
				fmt.Fprintf(&b, "[truncated at %d entries; list a subdirectory for more]\n", limit)
			}
			return b.String(), nil
		})
}

func walkTree(b *strings.Builder, dir string, level, maxDepth int, count *int, limit int) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		fmt.Fprintf(b, "%s[unreadable: %v]\n", strings.Repeat("  ", level), err)
		return
	}
	for _, e := range entries {
		if *count >= limit {
			return
		}
		name := e.Name()
		if e.IsDir() && skipDirs[name] {
			continue
		}
		*count++
		indent := strings.Repeat("  ", level)
		if e.IsDir() {
			fmt.Fprintf(b, "%s%s/\n", indent, name)
			if level < maxDepth {
				walkTree(b, filepath.Join(dir, name), level+1, maxDepth, count, limit)
			}
		} else {
			fmt.Fprintf(b, "%s%s\n", indent, name)
		}
	}
}

// Paths decides which files the file tools may touch. Writes are limited to
// WorkDir; reads may additionally use ReadRoots (e.g. skill directories).
type Paths struct {
	WorkDir   string
	ReadRoots []string
	// Mount is how the shell sandbox sees WorkDir (e.g. "/workspace"). If the
	// model passes such a path to a file tool it is mapped back to WorkDir.
	Mount string
}

func NewPaths(workDir string, readRoots ...string) (*Paths, error) {
	abs, err := filepath.Abs(workDir)
	if err != nil {
		return nil, err
	}
	p := &Paths{WorkDir: realPath(abs)}
	for _, r := range readRoots {
		if a, err := filepath.Abs(r); err == nil {
			p.ReadRoots = append(p.ReadRoots, realPath(a))
		}
	}
	return p, nil
}

// Resolve turns a model-supplied path into an absolute, symlink-resolved path
// and checks that it is inside the allowed roots.
func (p *Paths) Resolve(path string, write bool) (string, error) {
	if path == "" {
		path = "."
	}
	if p.Mount != "" && (path == p.Mount || strings.HasPrefix(path, p.Mount+"/")) {
		path = strings.TrimPrefix(strings.TrimPrefix(path, p.Mount), "/")
		if path == "" {
			path = "."
		}
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(p.WorkDir, path)
	}
	full := realPath(filepath.Clean(path))
	roots := []string{p.WorkDir}
	if !write {
		roots = append(roots, p.ReadRoots...)
	}
	for _, r := range roots {
		if within(r, full) {
			return full, nil
		}
	}
	return "", fmt.Errorf("path %q is outside the allowed directory (%s)", path, p.WorkDir)
}

// Display returns a short path for messages shown to the model.
func (p *Paths) Display(full string) string {
	if rel, err := filepath.Rel(p.WorkDir, full); err == nil && within(p.WorkDir, full) {
		return filepath.ToSlash(rel)
	}
	return filepath.ToSlash(full)
}

func within(root, p string) bool {
	rel, err := filepath.Rel(root, p)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

// realPath resolves symlinks in the longest existing prefix of p, so that a
// symlink cannot be used to escape the working directory.
func realPath(p string) string {
	rest := ""
	cur := p
	for {
		if r, err := filepath.EvalSymlinks(cur); err == nil {
			return filepath.Join(r, rest)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return p
		}
		rest = filepath.Join(filepath.Base(cur), rest)
		cur = parent
	}
}
