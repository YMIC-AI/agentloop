//go:build !windows

package fstool

import (
	"io/fs"
	"runtime"
	"strings"
)

func nativePath(p string) string { return p }

// PathKey 是按路径记账（如读取记录）时的键：macOS 默认的文件系统不分大小写，键也不分。
func PathKey(p string) string {
	if runtime.GOOS == "darwin" {
		return strings.ToLower(p)
	}
	return p
}

func osHidden(fs.DirEntry) bool { return false }
