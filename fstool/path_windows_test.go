package fstool

import "testing"

func TestWindowsPaths(t *testing.T) {
	for in, want := range map[string]string{
		"/c/Users/x": "C:/Users/x",
		"/d":         "D:/",
		"/work/x":    "/work/x",
		"/cc/x":      "/cc/x",
	} {
		if got := nativePath(in); got != want {
			t.Errorf("nativePath(%q) = %q, want %q", in, got, want)
		}
	}
	if got := ResolveIn(`C:\w`, `C:\w`, "/c/Windows"); got != `C:\Windows` {
		t.Errorf("git bash path resolved to %q", got)
	}
	if PathKey(`C:\A.txt`) != PathKey(`c:\a.TXT`) {
		t.Error("keys are case sensitive")
	}
}
