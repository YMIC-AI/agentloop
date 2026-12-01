// Package fstool 是 agent 常用的文件工具（view、write、multiedit、ls、glob、grep）的执行部分：跨平台路径、文本编码识别与写回、写前的新鲜度核对。
package fstool

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/ymic-ai/agentloop/loop"
	"golang.org/x/text/transform"
)

// MaxImageBytes 是 ViewImage 能读的最大文件。
const MaxImageBytes = 3 << 20

const (
	defaultReadLimit = 200
	maxLineLen       = 2000
	maxLSEntries     = 1000
	maxGlobResults   = 100
	maxGrepMatches   = 100
	maxGrepLineLen   = 500
	maxGrepFileSize  = 10 << 20
)

var skipDirs = map[string]bool{"node_modules": true, "__pycache__": true}

type ViewParams struct {
	FilePath string `json:"file_path" description:"Path of the file to read (absolute, or relative to the working directory)"`
	Offset   int    `json:"offset,omitempty" description:"Line number to start reading from (0-based)"`
	Limit    int    `json:"limit,omitempty" description:"Number of lines to read (default 200)"`
}

type WriteParams struct {
	FilePath string `json:"file_path" description:"Path of the file to write (absolute, or relative to the working directory)"`
	Content  string `json:"content" description:"The full content to write"`
}

type EditParams struct {
	FilePath   string `json:"file_path" description:"Path of the file to modify (absolute, or relative to the working directory)"`
	OldString  string `json:"old_string" description:"Exact text to replace; empty to create a new file"`
	NewString  string `json:"new_string" description:"Replacement text"`
	ReplaceAll bool   `json:"replace_all,omitempty" description:"Replace every occurrence of old_string (default false)"`
}

type EditOp struct {
	OldString  string `json:"old_string" description:"Exact text to replace; empty only in the first edit, to create a new file"`
	NewString  string `json:"new_string" description:"Replacement text"`
	ReplaceAll bool   `json:"replace_all,omitempty" description:"Replace every occurrence (default false)"`
}

type MultiEditParams struct {
	FilePath string   `json:"file_path" description:"Path of the file to modify (absolute, or relative to the working directory)"`
	Edits    []EditOp `json:"edits" description:"Edits applied in order; each sees the result of the previous one"`
}

type LSParams struct {
	Path   string   `json:"path,omitempty" description:"Directory to list (default: the working directory)"`
	Ignore []string `json:"ignore,omitempty" description:"Glob patterns of names to skip"`
	Depth  int      `json:"depth,omitempty" description:"Maximum depth to descend (default unlimited)"`
}

type GlobParams struct {
	Pattern string `json:"pattern" description:"Glob pattern relative to path, e.g. \"**/*.py\" or \"src/*.{ts,tsx}\""`
	Path    string `json:"path,omitempty" description:"Directory to search in (default: the working directory)"`
}

type GrepParams struct {
	Pattern     string `json:"pattern" description:"Regular expression (RE2 syntax) to search for"`
	Path        string `json:"path,omitempty" description:"File or directory to search in (default: the working directory)"`
	Include     string `json:"include,omitempty" description:"Only search files whose name matches this glob, e.g. \"*.go\" or \"*.{ts,tsx}\""`
	LiteralText bool   `json:"literal_text,omitempty" description:"Treat pattern as literal text instead of a regex"`
}

// Fresh 是写已有文件前的核对：Check 为真时文件须在本会话看过（Mtime 为看过时的 mtime，0 即没看过）且之后没被改过。
type Fresh struct {
	Check bool  `json:"check,omitempty"`
	Mtime int64 `json:"mtime,omitempty"`
}

// File 是 View / Write / MultiEdit 的结果：给模型的文字，加上文件此刻的 mtime 供调用方记录。
type File struct {
	Text  string `json:"text"`
	Path  string `json:"path"`
	Mtime int64  `json:"mtime"`
}

// UserError 是该告诉模型的错误（不存在、匹配不唯一等），不是环境问题。
type UserError string

func (e UserError) Error() string { return string(e) }

func userErr(format string, a ...any) error { return UserError(fmt.Sprintf(format, a...)) }

// fsErr 把常见的文件系统错误翻成给模型看的话，其余原样上抛。
func fsErr(p string, err error) error {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return userErr("%s does not exist", p)
	case errors.Is(err, fs.ErrPermission):
		return userErr("permission denied: %s", p)
	case errors.Is(err, ErrNotRegular):
		return userErr("%s is not a regular file", p)
	}
	if pe, ok := errors.AsType[*fs.PathError](err); ok {
		return userErr("%s: %v", p, pe.Err)
	}
	return err
}

func isBinary(head []byte) bool { return bytes.IndexByte(head, 0) >= 0 }

// View 在读之前取 mtime：读的过程中被改了，记下的就比实际旧，之后的编辑会被拒，不会盖掉没看到的内容。
func View(p ViewParams) (File, error) {
	path := Resolve(p.FilePath)
	f, st, err := OpenRegular(path)
	if st != nil && st.IsDir() {
		return File{}, userErr("%s is a directory; use ls to list it", path)
	}
	if err != nil {
		return File{}, fsErr(path, err)
	}
	defer f.Close()
	text, err := readLines(f, path, p)
	return File{Text: text, Path: path, Mtime: st.ModTime().UnixNano()}, err
}

func readLines(f *os.File, path string, p ViewParams) (string, error) {
	limit := p.Limit
	if limit <= 0 {
		limit = defaultReadLimit
	}
	limit = min(limit, loop.ClipLines)
	r := bufio.NewReaderSize(f, 64<<10)
	head, _ := r.Peek(sniffLen)
	enc := sniff(head, len(head) < sniffLen)
	if enc.binary(head) {
		return "", userErr("%s is a binary file", path)
	}
	if enc.enc != nil {
		r = bufio.NewReaderSize(transform.NewReader(r, enc.enc.NewDecoder()), 64<<10)
	}
	var b strings.Builder
	n, shown, more := 0, 0, false
	for {
		line, err := r.ReadString('\n')
		if line == "" && err != nil {
			if err != io.EOF {
				return "", fsErr(path, err)
			}
			break
		}
		n++
		if n <= p.Offset {
			continue
		}
		if shown >= limit {
			more = true
			break
		}
		line = strings.TrimRight(line, "\r\n")
		if len(line) > maxLineLen {
			line = truncUTF8(line, maxLineLen) + "..."
		}
		row := fmt.Sprintf("%6d|%s\n", n, line)
		// 不超过工具结果的上限，免得读 spill 文件时结果又被存档；剩下的由模型按 offset 续读。
		if shown > 0 && b.Len()+len(row) > loop.ClipBytes {
			more = true
			break
		}
		b.WriteString(row)
		shown++
	}
	if n == 0 {
		return fmt.Sprintf("<file path=%q%s>\n(empty file)\n</file>", path, enc.attr()), nil
	}
	if shown == 0 {
		return "", userErr("offset %d is beyond the end of the file (%d lines)", p.Offset, n)
	}
	out := fmt.Sprintf("<file path=%q%s>\n%s</file>", path, enc.attr(), b.String())
	if more {
		last := p.Offset + shown
		out += fmt.Sprintf("\n(Showing lines %d-%d; the file has more. Use offset=%d to read more.)", p.Offset+1, last, last)
	}
	return out, nil
}

// ViewImage 返回图片文件的内容，格式由调用方按内容判断。
func ViewImage(p ViewParams) ([]byte, error) {
	path := Resolve(p.FilePath)
	f, st, err := OpenRegular(path)
	if st != nil && st.IsDir() {
		return nil, userErr("%s is a directory; use ls to list it", path)
	}
	if err != nil {
		return nil, fsErr(path, err)
	}
	defer f.Close()
	if st.Size() > MaxImageBytes {
		return nil, userErr("Image file is too large (%d bytes). Maximum size is %d bytes", st.Size(), MaxImageBytes)
	}
	b, err := io.ReadAll(f)
	if err != nil {
		return nil, fsErr(path, err)
	}
	return b, nil
}

func truncUTF8(s string, n int) string {
	for n > 0 && n < len(s) && s[n]&0xC0 == 0x80 {
		n--
	}
	return s[:n]
}

func Write(p WriteParams, fr Fresh) (File, error) {
	path := Resolve(p.FilePath)
	if err := checkFresh(path, fr); err != nil {
		return File{}, err
	}
	enc := encodingOf(path)
	m, n, err := writeText(path, p.Content, enc)
	if err != nil {
		return File{}, err
	}
	return File{Text: fmt.Sprintf("Wrote %d bytes to %s%s", n, path, enc.note()), Path: path, Mtime: m}, nil
}

// checkFresh 只管已存在的文件：新建不要求先看。
func checkFresh(path string, fr Fresh) error {
	st, err := os.Stat(path)
	if !fr.Check || err != nil || st.IsDir() {
		return nil
	}
	switch m := st.ModTime().UnixNano(); {
	case fr.Mtime == 0:
		return userErr("%s already exists and has not been viewed in this session; view it before modifying it", path)
	case m != fr.Mtime:
		return userErr("%s has been modified since you last viewed it (by a command, a coding agent or another session); view it again before modifying it", path)
	}
	return nil
}

func MultiEdit(p MultiEditParams, fr Fresh) (File, error) {
	path := Resolve(p.FilePath)
	if len(p.Edits) == 0 {
		return File{}, userErr("no edits given")
	}
	if err := checkFresh(path, fr); err != nil {
		return File{}, err
	}
	content, enc, err := readText(path)
	exists := err == nil
	switch {
	case errors.Is(err, fs.ErrNotExist) && p.Edits[0].OldString == "":
		enc = newFileEnc(path)
	case errors.Is(err, errBinary):
		return File{}, userErr("%s is a binary file", path)
	case err != nil:
		return File{}, fsErr(path, err)
	}
	total := 0
	for i, e := range p.Edits {
		where := ""
		if len(p.Edits) > 1 {
			where = fmt.Sprintf("edit %d: ", i+1)
		}
		if e.OldString == "" {
			if i > 0 || (exists && content != "") {
				return File{}, userErr("%sold_string is empty, which creates a new file, but %s already exists; give the exact text to replace or use write", where, path)
			}
			content, total = e.NewString, total+1
			continue
		}
		if e.OldString == e.NewString {
			return File{}, userErr("%sold_string and new_string are identical", where)
		}
		old, repl := e.OldString, e.NewString
		cnt := strings.Count(content, old)
		if cnt == 0 && strings.Contains(content, "\r\n") && !strings.Contains(old, "\r\n") {
			old, repl = strings.ReplaceAll(old, "\n", "\r\n"), strings.ReplaceAll(repl, "\n", "\r\n")
			cnt = strings.Count(content, old)
		}
		switch {
		case cnt == 0:
			return File{}, userErr("%sold_string not found in %s; view the file again and copy the exact text, including whitespace and indentation", where, path)
		case cnt > 1 && !e.ReplaceAll:
			return File{}, userErr("%sold_string appears %d times in %s; include more surrounding lines to make it unique, or set replace_all", where, cnt, path)
		case e.ReplaceAll:
			content = strings.ReplaceAll(content, old, repl)
		default:
			content = strings.Replace(content, old, repl, 1)
			cnt = 1
		}
		total += cnt
	}
	m, n, err := writeText(path, content, enc)
	if err != nil {
		return File{}, err
	}
	out := File{Path: path, Mtime: m, Text: fmt.Sprintf("Edited %s%s: %d replacement(s)", path, enc.note(), total)}
	if !exists {
		out.Text = fmt.Sprintf("Created %s (%d bytes)", path, n)
	}
	return out, nil
}

func hidden(d fs.DirEntry) bool {
	return strings.HasPrefix(d.Name(), ".") || skipDirs[d.Name()] || osHidden(d)
}

func LS(p LSParams) (string, error) {
	root := Resolve(p.Path)
	st, err := os.Stat(root)
	if err != nil {
		return "", fsErr(root, err)
	}
	if !st.IsDir() {
		return "", userErr("%s is not a directory", root)
	}
	var b strings.Builder
	head := root
	if !strings.HasSuffix(head, string(filepath.Separator)) {
		head += string(filepath.Separator)
	}
	b.WriteString(head + "\n")
	n, more := 0, false
	var walk func(dir string, depth int)
	walk = func(dir string, depth int) {
		es, err := os.ReadDir(dir)
		if err != nil {
			fmt.Fprintf(&b, "%s(unreadable: %v)\n", strings.Repeat("  ", depth+1), errors.Unwrap(err))
			return
		}
		for _, e := range es {
			if hidden(e) || slices.ContainsFunc(p.Ignore, func(g string) bool { return matchGlob(g, e.Name()) }) {
				continue
			}
			if n >= maxLSEntries {
				more = true
				return
			}
			n++
			name := e.Name()
			if e.IsDir() {
				name += "/"
			}
			fmt.Fprintf(&b, "%s- %s\n", strings.Repeat("  ", depth+1), name)
			if e.IsDir() && (p.Depth <= 0 || depth+1 < p.Depth) {
				walk(filepath.Join(dir, e.Name()), depth+1)
			}
		}
	}
	walk(root, 0)
	if more {
		fmt.Fprintf(&b, "\n(Listing stopped at %d entries. Use a deeper path, depth, or glob to narrow it down.)\n", maxLSEntries)
	}
	return b.String(), nil
}

type hit struct {
	path  string
	mtime time.Time
}

// walkFiles 跳过隐藏项与常见依赖目录；起点本身是文件时只回它。
func walkFiles(root string, fn func(path string, d fs.DirEntry) error) error {
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if path == root {
				return fsErr(root, err)
			}
			return nil
		}
		if path != root && hidden(d) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() || !d.Type().IsRegular() {
			return nil
		}
		return fn(path, d)
	})
}

func byMtime(hs []hit) {
	slices.SortFunc(hs, func(a, b hit) int { return b.mtime.Compare(a.mtime) })
}

func Glob(p GlobParams) (string, error) {
	if p.Pattern == "" {
		return "", userErr("pattern is required")
	}
	root := Resolve(p.Path)
	pattern := strings.TrimPrefix(filepath.ToSlash(p.Pattern), "./")
	if filepath.IsAbs(pattern) {
		rel, err := filepath.Rel(root, pattern)
		if err != nil || strings.HasPrefix(rel, "..") {
			return "", userErr("pattern must be relative to path %s", root)
		}
		pattern = filepath.ToSlash(rel)
	}
	var hs []hit
	err := walkFiles(root, func(path string, d fs.DirEntry) error {
		rel, _ := filepath.Rel(root, path)
		if matchGlob(pattern, filepath.ToSlash(rel)) {
			if info, err := d.Info(); err == nil {
				hs = append(hs, hit{path, info.ModTime()})
			}
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if len(hs) == 0 {
		return "No files found", nil
	}
	byMtime(hs)
	var b strings.Builder
	for i, h := range hs {
		if i == maxGlobResults {
			fmt.Fprintf(&b, "\n(Results truncated to %d of %d. Use a more specific pattern or path.)\n", maxGlobResults, len(hs))
			break
		}
		b.WriteString(h.path + "\n")
	}
	return b.String(), nil
}

type grepFile struct {
	hit
	lines []string
}

func Grep(p GrepParams) (string, error) {
	if p.Pattern == "" {
		return "", userErr("pattern is required")
	}
	expr := p.Pattern
	if p.LiteralText {
		expr = regexp.QuoteMeta(expr)
	}
	re, err := regexp.Compile(expr)
	if err != nil {
		return "", userErr("invalid regex: %v", err)
	}
	root := Resolve(p.Path)
	var files []grepFile
	total := 0
	err = walkFiles(root, func(path string, d fs.DirEntry) error {
		if p.Include != "" && !matchGlob(p.Include, d.Name()) {
			return nil
		}
		info, err := d.Info()
		if err != nil || info.Size() > maxGrepFileSize {
			return nil
		}
		n, lines := grepOne(path, re)
		if n > 0 {
			files = append(files, grepFile{hit{path, info.ModTime()}, lines})
			total += n
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if total == 0 {
		return "No matches found", nil
	}
	slices.SortFunc(files, func(a, b grepFile) int { return b.mtime.Compare(a.mtime) })
	var b strings.Builder
	fmt.Fprintf(&b, "Found %d matches in %d files\n", total, len(files))
	shown := 0
	for _, f := range files {
		if shown >= maxGrepMatches {
			break
		}
		fmt.Fprintf(&b, "\n%s:\n", f.path)
		for _, l := range f.lines {
			if shown >= maxGrepMatches {
				break
			}
			b.WriteString(l)
			shown++
		}
	}
	if shown < total {
		fmt.Fprintf(&b, "\n(Showing %d of %d matches. Use a more specific pattern, path or include.)\n", shown, total)
	}
	return b.String(), nil
}

// grepOne 返回匹配的行数与前 maxGrepMatches 行；文件已限大小，不限行长。
func grepOne(path string, re *regexp.Regexp) (int, []string) {
	text, _, err := readText(path)
	if err != nil {
		return 0, nil
	}
	count := 0
	var out []string
	for n := 1; text != ""; n++ {
		var line string
		line, text, _ = strings.Cut(text, "\n")
		line = strings.TrimRight(line, "\r")
		if re.MatchString(line) {
			if count++; len(out) < maxGrepMatches {
				if len(line) > maxGrepLineLen {
					line = truncUTF8(line, maxGrepLineLen) + "..."
				}
				out = append(out, fmt.Sprintf("  Line %d: %s\n", n, line))
			}
		}
	}
	return count, out
}
