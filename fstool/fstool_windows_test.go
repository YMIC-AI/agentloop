package fstool

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestWindowsFS(t *testing.T) {
	if out, _ := LS(LSParams{Path: `C:\`}); !strings.HasPrefix(out, "C:\\\n") {
		t.Errorf("ls root header: %.20q", out)
	}

	dir := t.TempDir()
	h := filepath.Join(dir, "secret.txt")
	os.WriteFile(h, []byte("needle"), 0o644)
	os.WriteFile(filepath.Join(dir, "open.txt"), []byte("needle"), 0o644)
	p, _ := syscall.UTF16PtrFromString(h)
	if err := syscall.SetFileAttributes(p, syscall.FILE_ATTRIBUTE_HIDDEN); err != nil {
		t.Fatal(err)
	}
	if out, _ := LS(LSParams{Path: dir}); strings.Contains(out, "secret") || !strings.Contains(out, "open.txt") {
		t.Errorf("ls hidden: %q", out)
	}
	if out, _ := Grep(GrepParams{Pattern: "needle", Path: dir}); !strings.Contains(out, "Found 1 matches") {
		t.Errorf("grep hidden: %q", out)
	}

	f := filepath.Join(dir, "Case.txt")
	w, _ := Write(WriteParams{FilePath: f, Content: "x"}, Fresh{})
	v, _ := View(ViewParams{FilePath: strings.ToUpper(f)})
	if PathKey(w.Path) != PathKey(v.Path) {
		t.Errorf("keys differ: %q %q", w.Path, v.Path)
	}
}

func TestNewPS1HasBOM(t *testing.T) {
	f := filepath.Join(t.TempDir(), "a.ps1")
	if _, err := Write(WriteParams{FilePath: f, Content: "Write-Output '中文'\n"}, Fresh{}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(f); !strings.HasPrefix(string(b), "\xEF\xBB\xBF") {
		t.Fatalf("no BOM: %q", b)
	}
}
