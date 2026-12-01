package fstool

import (
	"errors"
	"path/filepath"
	"testing"
)

func TestResolveIn(t *testing.T) {
	WorkAlias = "/work"
	defer func() { WorkAlias = "" }()
	wd := filepath.Join(t.TempDir(), "agent")
	home := filepath.Join(t.TempDir(), "home")
	for in, want := range map[string]string{
		"/work":             wd,
		"/work/uploads/a/b": filepath.Join(wd, "uploads", "a", "b"),
		" x/../y ":          filepath.Join(wd, "y"),
		"":                  wd,
		"~":                 home,
		"~/a":               filepath.Join(home, "a"),
	} {
		if got := ResolveIn(wd, home, in); got != want {
			t.Errorf("ResolveIn(%q) = %q, want %q", in, got, want)
		}
	}
	if got := ResolveIn(wd, home, "/workspace"); got == filepath.Join(wd, "space") {
		t.Errorf("/workspace mapped to %q", got)
	}
}

func TestOpenRegularDir(t *testing.T) {
	if _, st, err := OpenRegular(t.TempDir()); !errors.Is(err, ErrNotRegular) || st == nil || !st.IsDir() {
		t.Fatal(st, err)
	}
}
