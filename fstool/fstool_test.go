package fstool

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ymic-ai/agentloop/loop"
)

func isUserErr(err error) bool {
	_, ok := errors.AsType[UserError](err)
	return ok
}

func TestMatchGlob(t *testing.T) {
	for _, c := range []struct {
		pat, name string
		want      bool
	}{
		{"*.go", "a.go", true},
		{"*.go", "x/a.go", false},
		{"**/*.go", "a.go", true},
		{"**/*.go", "x/y/a.go", true},
		{"src/**", "src/a/b", true},
		{"*.{ts,tsx}", "a.tsx", true},
		{"*.{ts,tsx}", "a.js", false},
		{"a/{b,c/{d,e}}/f", "a/c/e/f", true},
	} {
		if got := matchGlob(c.pat, c.name); got != c.want {
			t.Errorf("%s ~ %s: got %v", c.pat, c.name, got)
		}
	}
}

func TestFileOps(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "sub", "a.txt")

	if _, err := Write(WriteParams{FilePath: f, Content: "one\ntwo\nthree\ntwo\n"}, Fresh{}); err != nil {
		t.Fatal(err)
	}
	vo, err := View(ViewParams{FilePath: f, Offset: 1, Limit: 2})
	out := vo.Text
	if err != nil || !strings.Contains(out, "     2|two\n     3|three\n") || !strings.Contains(out, "Use offset=3") {
		t.Fatalf("view: %q %v", out, err)
	}
	if _, err := View(ViewParams{FilePath: filepath.Join(dir, "nope")}); !isUserErr(err) {
		t.Fatalf("view missing: %v", err)
	}
	if _, err := View(ViewParams{FilePath: dir}); !isUserErr(err) {
		t.Fatalf("view dir: %v", err)
	}
	os.WriteFile(filepath.Join(dir, "bin"), []byte{1, 0, 2}, 0o644)
	if _, err := View(ViewParams{FilePath: filepath.Join(dir, "bin")}); !isUserErr(err) {
		t.Fatalf("view binary: %v", err)
	}
	wide := filepath.Join(t.TempDir(), "wide.txt")
	os.WriteFile(wide, []byte(strings.Repeat(strings.Repeat("w", maxLineLen)+"\n", 100)), 0o644)
	vo, err = View(ViewParams{FilePath: wide, Limit: 100})
	out = vo.Text
	if err != nil || loop.Oversized(out) || !strings.Contains(out, "Use offset=") {
		t.Fatalf("view wide: %d bytes %v", len(out), err)
	}

	edit := func(old, new string, all bool) error {
		_, err := MultiEdit(MultiEditParams{FilePath: f, Edits: []EditOp{{old, new, all}}}, Fresh{})
		return err
	}
	if err := edit("two", "2", false); !isUserErr(err) || !strings.Contains(err.Error(), "2 times") {
		t.Fatalf("ambiguous: %v", err)
	}
	if err := edit("missing", "x", false); !isUserErr(err) {
		t.Fatalf("not found: %v", err)
	}
	if err := edit("", "x", false); !isUserErr(err) {
		t.Fatalf("create over existing: %v", err)
	}
	if err := edit("two", "2", true); err != nil {
		t.Fatal(err)
	}
	_, err = MultiEdit(MultiEditParams{FilePath: f, Edits: []EditOp{{OldString: "one", NewString: "1"}, {OldString: "nothere", NewString: "x"}}}, Fresh{})
	if !isUserErr(err) || !strings.HasPrefix(err.Error(), "edit 2:") {
		t.Fatalf("multiedit failure: %v", err)
	}
	if b, _ := os.ReadFile(f); string(b) != "one\n2\nthree\n2\n" {
		t.Fatalf("failed multiedit wrote: %q", b)
	}
	if _, err := MultiEdit(MultiEditParams{FilePath: f, Edits: []EditOp{{OldString: "one", NewString: "1"}, {OldString: "1\n2", NewString: "12"}}}, Fresh{}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(f); string(b) != "12\nthree\n2\n" {
		t.Fatalf("multiedit: %q", b)
	}

	crlf := filepath.Join(dir, "crlf.txt")
	os.WriteFile(crlf, []byte("a\r\nb\r\n"), 0o644)
	if _, err := MultiEdit(MultiEditParams{FilePath: crlf, Edits: []EditOp{{OldString: "a\nb", NewString: "x\ny"}}}, Fresh{}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(crlf); string(b) != "x\r\ny\r\n" {
		t.Fatalf("crlf: %q", b)
	}
	created := filepath.Join(dir, "new", "n.txt")
	if out, err := MultiEdit(MultiEditParams{FilePath: created, Edits: []EditOp{{NewString: "hi"}}}, Fresh{Check: true}); err != nil || !strings.HasPrefix(out.Text, "Created") {
		t.Fatalf("create: %+v %v", out, err)
	}

	os.MkdirAll(filepath.Join(dir, ".git"), 0o755)
	os.WriteFile(filepath.Join(dir, ".git", "x.txt"), []byte("two"), 0o644)
	out, _ = LS(LSParams{Path: dir})
	if !strings.Contains(out, "- sub/\n    - a.txt") || strings.Contains(out, ".git") {
		t.Fatalf("ls: %q", out)
	}
	out, _ = Glob(GlobParams{Pattern: "**/*.txt", Path: dir})
	if strings.Count(out, "\n") != 3 || strings.Contains(out, ".git") {
		t.Fatalf("glob: %q", out)
	}
	out, _ = Grep(GrepParams{Pattern: "thr.e", Path: dir, Include: "*.txt"})
	if !strings.Contains(out, "Found 1 matches") || !strings.Contains(out, "Line 2: three") {
		t.Fatalf("grep: %q", out)
	}
	if _, err := Grep(GrepParams{Pattern: "(", Path: dir}); !isUserErr(err) {
		t.Fatalf("bad regex: %v", err)
	}
	if out, _ := Grep(GrepParams{Pattern: "(", Path: dir, LiteralText: true}); out != "No matches found" {
		t.Fatalf("literal: %q", out)
	}

	big := filepath.Join(t.TempDir(), "big.log")
	os.WriteFile(big, []byte(strings.Repeat("x", 2<<20)+"\n"+strings.Repeat("hit\n", 150)), 0o644)
	out, _ = Grep(GrepParams{Pattern: "hit", Path: big})
	if !strings.Contains(out, "Found 150 matches") || !strings.Contains(out, "Line 2: hit") || !strings.Contains(out, "Showing 100 of 150") {
		t.Fatalf("grep long line: %.200q", out)
	}
}

func TestFresh(t *testing.T) {
	f := filepath.Join(t.TempDir(), "a.txt")
	w, err := Write(WriteParams{FilePath: f, Content: "one\n"}, Fresh{Check: true})
	if err != nil || w.Mtime == 0 || w.Path != f {
		t.Fatalf("create needs no view: %+v %v", w, err)
	}
	edit := func(fr Fresh) (File, error) {
		return MultiEdit(MultiEditParams{FilePath: f, Edits: []EditOp{{OldString: "one", NewString: "two"}}}, fr)
	}
	if _, err := edit(Fresh{Check: true}); !isUserErr(err) || !strings.Contains(err.Error(), "has not been viewed") {
		t.Fatalf("unviewed: %v", err)
	}
	if _, err := Write(WriteParams{FilePath: f, Content: "x"}, Fresh{Check: true}); !isUserErr(err) {
		t.Fatalf("overwrite unviewed: %v", err)
	}
	v, _ := View(ViewParams{FilePath: f})
	if v.Mtime != w.Mtime {
		t.Fatalf("view mtime %d, write mtime %d", v.Mtime, w.Mtime)
	}
	os.Chtimes(f, time.Now(), time.Unix(0, v.Mtime).Add(time.Second))
	if _, err := edit(Fresh{Check: true, Mtime: v.Mtime}); !isUserErr(err) || !strings.Contains(err.Error(), "modified since") {
		t.Fatalf("stale: %v", err)
	}
	v, _ = View(ViewParams{FilePath: f})
	e, err := edit(Fresh{Check: true, Mtime: v.Mtime})
	if err != nil || e.Mtime == 0 {
		t.Fatalf("fresh edit: %+v %v", e, err)
	}
	if _, err := MultiEdit(MultiEditParams{FilePath: f, Edits: []EditOp{{OldString: "two", NewString: "three"}}}, Fresh{Check: true, Mtime: e.Mtime}); err != nil {
		t.Fatalf("edit after own edit: %v", err)
	}
}
