package fstool

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/encoding/unicode"
)

func TestSniff(t *testing.T) {
	gbk, _ := simplifiedchinese.GBK.NewEncoder().Bytes([]byte("第一行 中文\n第二行\n"))
	u16, _ := encUTF16LE.enc.NewEncoder().Bytes([]byte("中文\n"))
	for _, c := range []struct {
		in   []byte
		eof  bool
		want string
	}{
		{[]byte("plain ascii"), true, ""},
		{[]byte("中文"), true, ""},
		{[]byte("中文")[:4], false, ""},
		{gbk, true, "gbk"},
		{gbk[:len(gbk)-2], false, "gbk"},
		{u16, true, "utf-16le"},
		{append([]byte{0xEF, 0xBB, 0xBF}, "中"...), true, "utf-8 with BOM"},
		{[]byte{0x81, 0x00, 0x02}, true, ""},
		{[]byte{0xFF, 0xFF, 0xFF}, true, ""},
	} {
		if got := sniff(c.in, c.eof).name; got != c.want {
			t.Errorf("sniff(%x, %v) = %q, want %q", c.in, c.eof, got, c.want)
		}
	}
	mixed := append(gbk, []byte("中文")...)
	if s, e, _ := decodeText(mixed); e.enc != nil || s != string(mixed) {
		t.Fatalf("mixed decoded as %q", e.name)
	}
}

func TestEncodedFiles(t *testing.T) {
	dir := t.TempDir()
	gbkEnc := func(s string) []byte {
		b, _ := simplifiedchinese.GBK.NewEncoder().Bytes([]byte(s))
		return b
	}
	g := filepath.Join(dir, "g.txt")
	os.WriteFile(g, gbkEnc("第一行\r\n你好 世界\r\n"), 0o644)
	vo, err := View(ViewParams{FilePath: g})
	if err != nil || !strings.Contains(vo.Text, `encoding="gbk"`) || !strings.Contains(vo.Text, "     2|你好 世界\n") {
		t.Fatalf("view gbk: %q %v", vo.Text, err)
	}
	out, err := Grep(GrepParams{Pattern: "你好", Path: dir})
	if err != nil || !strings.Contains(out, "Line 2: 你好 世界") {
		t.Fatalf("grep gbk: %q %v", out, err)
	}
	eo, err := MultiEdit(MultiEditParams{FilePath: g, Edits: []EditOp{{OldString: "你好 世界\n", NewString: "再见\n"}}}, Fresh{})
	if err != nil || !strings.Contains(eo.Text, "gbk") {
		t.Fatalf("edit gbk: %+v %v", eo, err)
	}
	if b, _ := os.ReadFile(g); !bytes.Equal(b, gbkEnc("第一行\r\n再见\r\n")) {
		t.Fatalf("edit gbk wrote %x", b)
	}
	if _, err := MultiEdit(MultiEditParams{FilePath: g, Edits: []EditOp{{OldString: "再见", NewString: "😀"}}}, Fresh{}); !isUserErr(err) {
		t.Fatalf("unrepresentable: %v", err)
	}
	if _, err := Write(WriteParams{FilePath: g, Content: "全部重写\n"}, Fresh{}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(g); !bytes.Equal(b, gbkEnc("全部重写\n")) {
		t.Fatalf("write gbk wrote %x", b)
	}

	u := filepath.Join(dir, "u.txt")
	u16 := unicode.UTF16(unicode.LittleEndian, unicode.UseBOM).NewEncoder()
	b, _ := u16.Bytes([]byte("a\r\n中文\r\n"))
	os.WriteFile(u, b, 0o644)
	vo, err = View(ViewParams{FilePath: u})
	if err != nil || !strings.Contains(vo.Text, `encoding="utf-16le"`) || !strings.Contains(vo.Text, "     2|中文\n") {
		t.Fatalf("view utf-16: %q %v", vo.Text, err)
	}
	if _, err := MultiEdit(MultiEditParams{FilePath: u, Edits: []EditOp{{OldString: "中文", NewString: "改了"}}}, Fresh{}); err != nil {
		t.Fatal(err)
	}
	want, _ := u16.Bytes([]byte("a\r\n改了\r\n"))
	if b, _ := os.ReadFile(u); !bytes.Equal(b, want) {
		t.Fatalf("edit utf-16 wrote %x", b)
	}

	bom := filepath.Join(dir, "bom.txt")
	os.WriteFile(bom, []byte("\xEF\xBB\xBFx\n"), 0o644)
	if vo, _ := View(ViewParams{FilePath: bom}); !strings.Contains(vo.Text, "     1|x\n") {
		t.Fatalf("view bom: %q", vo.Text)
	}
	MultiEdit(MultiEditParams{FilePath: bom, Edits: []EditOp{{OldString: "x", NewString: "y"}}}, Fresh{})
	if b, _ := os.ReadFile(bom); string(b) != "\xEF\xBB\xBFy\n" {
		t.Fatalf("edit bom wrote %q", b)
	}
}

func TestLSHeader(t *testing.T) {
	out, err := LS(LSParams{Path: t.TempDir()})
	if err != nil || strings.Contains(out, string(filepath.Separator)+"/") {
		t.Fatalf("ls header: %q %v", out, err)
	}
}
