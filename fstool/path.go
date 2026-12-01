package fstool

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// WorkAlias 非空时，以它开头的路径按工作目录解析：使用方把沙箱里的工作目录写成固定路径（如 /work）给模型时设置，让这些路径在别的机器上也能用。
var WorkAlias string

// Resolve 以本进程的 cwd 与 HOME 解析工具给的路径；平台差异在 path_*.go。
func Resolve(p string) string {
	wd, _ := os.Getwd()
	home, _ := os.UserHomeDir()
	return ResolveIn(wd, home, p)
}

// ResolveIn 支持相对 wd 的路径、~、WorkAlias，Windows 上还有 Git Bash 的 /c/ 写法。
func ResolveIn(wd, home, p string) string {
	p = nativePath(strings.TrimSpace(p))
	if rest, ok := strings.CutPrefix(p, WorkAlias); ok && WorkAlias != "" && (rest == "" || rest[0] == '/') {
		p = wd + rest
	}
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		p = home + p[1:]
	}
	if p == "" {
		p = wd
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(wd, p)
	}
	return filepath.Clean(p)
}

var ErrNotRegular = errors.New("not a regular file")

// OpenRegular 只读打开普通文件。O_NONBLOCK 让 FIFO 卡不住 open，类型在 open 之后核对；不是普通文件时仍返回 info，便于调用方区分目录。
func OpenRegular(p string) (*os.File, fs.FileInfo, error) {
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	st, err := f.Stat()
	if err == nil && !st.Mode().IsRegular() {
		err = ErrNotRegular
	}
	if err != nil {
		f.Close()
		return nil, st, err
	}
	return f, st, nil
}
