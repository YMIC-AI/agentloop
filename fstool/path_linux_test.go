package fstool

import (
	"errors"
	"path/filepath"
	"syscall"
	"testing"
)

func TestOpenRegularFIFO(t *testing.T) {
	p := filepath.Join(t.TempDir(), "fifo")
	if err := syscall.Mkfifo(p, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := OpenRegular(p); !errors.Is(err, ErrNotRegular) {
		t.Fatal(err)
	}
}
