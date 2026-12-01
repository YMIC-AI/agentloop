package fstool

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/encoding/unicode"
)

const sniffLen = 8 << 10

// textEnc 是文本文件的编码：enc 为 nil 即按原样当 UTF-8，不做转换。
type textEnc struct {
	name string
	enc  encoding.Encoding
}

var (
	encUTF8BOM = textEnc{"utf-8 with BOM", unicode.UTF8BOM}
	encUTF16LE = textEnc{"utf-16le", unicode.UTF16(unicode.LittleEndian, unicode.UseBOM)}
	encUTF16BE = textEnc{"utf-16be", unicode.UTF16(unicode.BigEndian, unicode.UseBOM)}
	encGBK     = textEnc{"gbk", simplifiedchinese.GBK}
)

// sniff 按文件开头判断编码，eof 表示 head 已是全文：BOM 为准；不是合法 UTF-8 而能整段按 GBK 解开的当 GBK。
func sniff(head []byte, eof bool) textEnc {
	switch {
	case bytes.HasPrefix(head, []byte{0xEF, 0xBB, 0xBF}):
		return encUTF8BOM
	case bytes.HasPrefix(head, []byte{0xFF, 0xFE}) && !bytes.HasPrefix(head, []byte{0xFF, 0xFE, 0, 0}):
		return encUTF16LE
	case bytes.HasPrefix(head, []byte{0xFE, 0xFF}):
		return encUTF16BE
	case isBinary(head) || validUTF8(head, eof):
		return textEnc{}
	case validGBK(head, eof):
		return encGBK
	}
	return textEnc{}
}

// validUTF8 不是全文时容许末尾截断半个字符。
func validUTF8(b []byte, eof bool) bool {
	if utf8.Valid(b) {
		return true
	}
	for k := 1; !eof && k <= 3 && k < len(b); k++ {
		if utf8.Valid(b[:len(b)-k]) {
			return true
		}
	}
	return false
}

func validGBK(b []byte, eof bool) bool {
	ok := func(b []byte) bool {
		s, err := simplifiedchinese.GBK.NewDecoder().Bytes(b)
		return err == nil && !bytes.ContainsRune(s, utf8.RuneError)
	}
	return ok(b) || !eof && len(b) > 1 && ok(b[:len(b)-1])
}

func (e textEnc) binary(head []byte) bool { return e.enc == nil && isBinary(head) }

var errBinary = errors.New("binary file")

// readText 读整个文件并转成 UTF-8。
func readText(path string) (string, textEnc, error) {
	f, _, err := OpenRegular(path)
	if err != nil {
		return "", textEnc{}, err
	}
	defer f.Close()
	raw, err := io.ReadAll(f)
	if err != nil {
		return "", textEnc{}, err
	}
	return decodeText(raw)
}

// decodeText 转回去和原字节不一致的（混了别的编码、有坏字节）按原样处理，免得写回时改坏。
func decodeText(raw []byte) (string, textEnc, error) {
	head := raw[:min(len(raw), sniffLen)]
	e := sniff(head, len(raw) <= sniffLen)
	if e.binary(head) {
		return "", e, errBinary
	}
	if e.enc != nil {
		if s, err := e.enc.NewDecoder().Bytes(raw); err == nil {
			if back, err := e.encode(string(s)); err == nil && bytes.Equal(back, raw) {
				return string(s), e, nil
			}
		}
	}
	return string(raw), textEnc{}, nil
}

// encodingOf 是写 path 要用的编码：已有文件沿用它的，新建的见 newFileEnc。
func encodingOf(path string) textEnc {
	f, _, err := OpenRegular(path)
	if err != nil {
		return newFileEnc(path)
	}
	defer f.Close()
	head := make([]byte, sniffLen)
	n, _ := io.ReadFull(f, head)
	return sniff(head[:n], n < sniffLen)
}

// newFileEnc：Windows PowerShell 5.1 把没有 BOM 的 .ps1 当系统代码页读，中文会乱。
func newFileEnc(path string) textEnc {
	if runtime.GOOS == "windows" && strings.EqualFold(filepath.Ext(path), ".ps1") {
		return encUTF8BOM
	}
	return textEnc{}
}

// writeText 按 e 编码后写入，返回写后的 mtime 与字节数。
func writeText(path, s string, e textEnc) (int64, int, error) {
	data, err := e.encode(s)
	if err != nil {
		return 0, 0, err
	}
	if st, err := os.Stat(path); err == nil && st.IsDir() {
		return 0, 0, userErr("%s is a directory", path)
	} else if err == nil && !st.Mode().IsRegular() {
		return 0, 0, userErr("%s is not a regular file", path)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return 0, 0, fsErr(filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return 0, 0, fsErr(path, err)
	}
	st, err := os.Stat(path)
	if err != nil {
		return 0, 0, fsErr(path, err)
	}
	return st.ModTime().UnixNano(), len(data), nil
}

func (e textEnc) encode(s string) ([]byte, error) {
	if e.enc == nil {
		return []byte(s), nil
	}
	b, err := e.enc.NewEncoder().Bytes([]byte(s))
	if err != nil {
		return nil, userErr("the file is %s-encoded and the new content has characters %s cannot represent; use only representable characters, or convert the file to UTF-8 with a command first", e.name, e.name)
	}
	return b, nil
}

// attr 是附在 <file> 标签上的编码说明。
func (e textEnc) attr() string {
	if e.enc == nil {
		return ""
	}
	return ` encoding="` + e.name + `"`
}

// note 是写入结果里的编码说明。
func (e textEnc) note() string {
	if e.enc == nil {
		return ""
	}
	return " (kept its " + e.name + " encoding)"
}
