package fstool

import (
	"io/fs"
	"strings"
	"syscall"
)

// nativePath 把 Git Bash 写法的 /c/Users/... 换成 C:/Users/...。
func nativePath(p string) string {
	if len(p) >= 2 && p[0] == '/' && isLetter(p[1]) && (len(p) == 2 || p[2] == '/' || p[2] == '\\') {
		return strings.ToUpper(p[1:2]) + ":/" + strings.TrimLeft(p[2:], `/\`)
	}
	return p
}

func isLetter(c byte) bool { return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' }

// PathKey 是按路径记账（如读取记录）时的键：文件系统不分大小写，键也不分。
func PathKey(p string) string { return strings.ToLower(p) }

// osHidden 报告系统层面的隐藏标记（Windows 的隐藏属性），以点开头的名字由调用方自己判断。
func osHidden(d fs.DirEntry) bool {
	info, err := d.Info()
	if err != nil {
		return false
	}
	a, ok := info.Sys().(*syscall.Win32FileAttributeData)
	return ok && a.FileAttributes&syscall.FILE_ATTRIBUTE_HIDDEN != 0
}
