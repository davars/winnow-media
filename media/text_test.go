package media

import (
	"archive/zip"
	"bytes"
	stdflate "compress/flate"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"
)

const noToolTypes = typeTextPlain

// textProcessor returns a Processor that reads the types, closed when the test
// ends. A reader that runs in this process needs no tool, so under -short it
// is an argv Processor that starts nothing.
func textProcessor(t *testing.T, types ...string) *Processor {
	t.Helper()
	return stubProcessor(t, Config{TextTypes: types})
}

// extractBytes writes data to a file and extracts it as typ, returning the
// description and the text written.
func extractBytes(t *testing.T, p *Processor, typ string, data []byte, opts TextOptions) (Text, string, error) {
	t.Helper()
	opts.Type = typ
	dir := t.TempDir()
	text, _, err := p.ExtractText(context.Background(), writeFile(t, "content", data), dir, opts)
	if err != nil {
		if entries, _ := os.ReadDir(dir); len(entries) != 0 {
			t.Errorf("a failed call left %d entries in its directory", len(entries))
		}
		return Text{}, "", err
	}
	body, rerr := os.ReadFile(filepath.Join(dir, text.Name))
	if rerr != nil {
		t.Fatal(rerr)
	}
	if int64(len(body)) != text.Bytes || int64(utf8.RuneCount(body)) != text.Chars || !utf8.Valid(body) {
		t.Errorf("Text %+v does not describe the %d-byte file %q", text, len(body), body)
	}
	return text, string(body), nil
}

func mustExtract(t *testing.T, p *Processor, typ string, data []byte, opts TextOptions) (Text, string) {
	t.Helper()
	text, body, err := extractBytes(t, p, typ, data, opts)
	if err != nil {
		t.Fatal(err)
	}
	return text, body
}

func TestTextTypesAreSortedAndNameableTogether(t *testing.T) {
	t.Parallel()
	types := TextTypes()
	if !slices.IsSorted(types) || len(slices.Compact(slices.Clone(types))) != len(types) {
		t.Errorf("TextTypes() = %v, want a sorted list without repeats", types)
	}
	if !slices.Contains(types, typeTextPlain) {
		t.Errorf("TextTypes() = %v lacks %s", types, typeTextPlain)
	}
	types[0] = "changed"
	if TextTypes()[0] == "changed" {
		t.Error("TextTypes returned the package's own slice")
	}
	if _, err := deriveProcessor(Config{TextTypes: TextTypes()}); err != nil {
		t.Errorf("naming every type of TextTypes(): %v", err)
	}
	if _, err := deriveProcessor(Config{TextTypes: []string{"text/csv"}}); err == nil {
		t.Error("a type TextTypes does not list was accepted")
	}
}

func TestTextTypesNeedNoTool(t *testing.T) {
	t.Parallel()
	with, err := deriveProcessor(Config{TextTypes: []string{typeTextPlain, typeXLSX, typeEML}})
	if err != nil {
		t.Fatal(err)
	}
	without, err := deriveProcessor(Config{})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(with.toolNames, without.toolNames) {
		t.Errorf("tools = %v, want %v: these readers run in this process", with.toolNames, without.toolNames)
	}
}

func TestExtractTextRefusesATypeNotConfigured(t *testing.T) {
	t.Parallel()
	p := textProcessor(t, typeTextPlain)
	for _, typ := range []string{"", typeXLSX, "text/csv"} {
		if _, _, err := extractBytes(t, p, typ, []byte("x"), TextOptions{}); !errors.Is(err, ErrUnsupportedType) {
			t.Errorf("Type %q: err = %v, want ErrUnsupportedType", typ, err)
		}
	}
	none := textProcessor(t)
	if _, _, err := extractBytes(t, none, typeTextPlain, []byte("x"), TextOptions{}); !errors.Is(err, ErrUnsupportedType) {
		t.Errorf("a Processor with no TextTypes: err = %v, want ErrUnsupportedType", err)
	}
}

func TestExtractTextReadsPlainTextAsItIs(t *testing.T) {
	t.Parallel()
	p := textProcessor(t, TextTypes()...)
	text, body := mustExtract(t, p, typeTextPlain, []byte("the quick brown fox"), TextOptions{})
	if body != "the quick brown fox" || text.Reader != "direct" || text.Name != "000.txt" || text.Truncated {
		t.Errorf("text = %+v, body %q", text, body)
	}
	for _, typ := range directTextTypes {
		text, body := mustExtract(t, p, typ, []byte("export const answer = 42;\n"), TextOptions{})
		if body != "export const answer = 42;\n" || text.Reader != "direct" {
			t.Errorf("%s: text = %+v, body %q", typ, text, body)
		}
	}
}

func TestExtractTextCountsRunesNotBytes(t *testing.T) {
	t.Parallel()
	const content = "héllo wörld 世界 — em dash"
	text, _ := mustExtract(t, textProcessor(t, noToolTypes), typeTextPlain, []byte(content), TextOptions{})
	if want := int64(utf8.RuneCountInString(content)); text.Chars != want || text.Bytes != int64(len(content)) || text.Chars == text.Bytes {
		t.Errorf("Chars, Bytes = %d, %d; want %d runes in %d bytes", text.Chars, text.Bytes, want, len(content))
	}
}

func TestExtractTextOfNothingIsAnEmptyFile(t *testing.T) {
	t.Parallel()
	text, body := mustExtract(t, textProcessor(t, noToolTypes), typeTextPlain, nil, TextOptions{})
	if body != "" || text.Bytes != 0 || text.Chars != 0 || text.Truncated || text.Reader != "direct" {
		t.Errorf("text = %+v, body %q", text, body)
	}
}

func TestExtractTextReplacesInvalidUTF8(t *testing.T) {
	t.Parallel()
	_, body := mustExtract(t, textProcessor(t, noToolTypes), typeTextPlain, []byte("valid text \xff\xfe more text\xe4\xb8"), TextOptions{})
	if want := "valid text � more text�"; body != want {
		t.Errorf("body = %q, want %q", body, want)
	}
}

// The sink replaces runs of invalid bytes as bytes.ToValidUTF8 does, however
// the reader's writes cut them.
func TestTextSinkMatchesToValidUTF8AcrossWrites(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewSource(1))
	alphabet := []byte{'a', 'b', 0xff, 0xfe, 0x80, 0xe4, 0xb8, 0x96, 0xc3, 0xa9, 0xf0, 0x9f, 0x98, 0x80, 0xef, 0xbf, 0xbd}
	for i := range 2000 {
		in := make([]byte, rng.Intn(40))
		for j := range in {
			in[j] = alphabet[rng.Intn(len(alphabet))]
		}
		path := filepath.Join(t.TempDir(), "out")
		s, err := newTextSink(path, 1<<20, func() {})
		if err != nil {
			t.Fatal(err)
		}
		for rest := in; len(rest) > 0; {
			n := min(1+rng.Intn(5), len(rest))
			if _, err := s.Write(rest[:n]); err != nil {
				t.Fatal(err)
			}
			rest = rest[n:]
		}
		got, err := s.finish()
		if err != nil {
			t.Fatal(err)
		}
		want := bytes.ToValidUTF8(in, []byte("�"))
		body, _ := os.ReadFile(path)
		if !bytes.Equal(body, want) || got.Chars != int64(utf8.RuneCount(want)) {
			t.Fatalf("input %d, %x: wrote %x (%d runes), want %x", i, in, body, got.Chars, want)
		}
	}
}

// Under a cap, the sink writes what replacing the whole output with
// bytes.ToValidUTF8 and then cutting it at the cap on a rune boundary would,
// and reports truncation exactly when that output is longer than the cap:
// also when a run of invalid bytes, or a rune the writes split, spans the cap.
func TestTextSinkMatchesToValidUTF8ThenCutUnderACap(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewSource(2))
	alphabet := []byte{'a', 0xff, 0xfe, 0x80, 0xe4, 0xb8, 0x96, 0xc3, 0xa9, 0xf0, 0x9f, 0x98, 0x80, 0xef, 0xbf, 0xbd}
	dir := t.TempDir()
	for i := range 20000 {
		in := make([]byte, rng.Intn(48))
		for j := range in {
			in[j] = alphabet[rng.Intn(len(alphabet))]
		}
		max := 1 + rng.Intn(24)
		want := bytes.ToValidUTF8(in, []byte("�"))
		wantTruncated := len(want) > max
		if wantTruncated {
			cut := max
			for cut > 0 && !utf8.RuneStart(want[cut]) {
				cut--
			}
			want = want[:cut]
		}
		path := filepath.Join(dir, fmt.Sprint(i))
		s, err := newTextSink(path, int64(max), func() {})
		if err != nil {
			t.Fatal(err)
		}
		for rest := in; len(rest) > 0; {
			n := min(1+rng.Intn(5), len(rest))
			if _, err := s.Write(rest[:n]); err != nil {
				if !errors.Is(err, errTextFull) {
					t.Fatal(err)
				}
				break
			}
			rest = rest[n:]
		}
		got, err := s.finish()
		if err != nil {
			t.Fatal(err)
		}
		body, _ := os.ReadFile(path)
		if !bytes.Equal(body, want) || got.Truncated != wantTruncated || got.Bytes != int64(len(want)) || got.Chars != int64(utf8.RuneCount(want)) {
			t.Fatalf("input %d, %x, cap %d: wrote %x, truncated %v; want %x, truncated %v", i, in, max, body, got.Truncated, want, wantTruncated)
		}
	}
}

func TestExtractTextCutsOnARuneBoundary(t *testing.T) {
	t.Parallel()
	p := textProcessor(t, noToolTypes)
	// "世" is three bytes, so a cut at 10 lands inside a rune.
	text, body := mustExtract(t, p, typeTextPlain, []byte(strings.Repeat("世", 100)), TextOptions{MaxBytes: 10})
	if body != strings.Repeat("世", 3) || !text.Truncated || text.Bytes != 9 || text.Chars != 3 {
		t.Errorf("text = %+v, body %q", text, body)
	}
	// Text that ends exactly at the cap is not truncated.
	text, body = mustExtract(t, p, typeTextPlain, []byte("abcdefghij"), TextOptions{MaxBytes: 10})
	if body != "abcdefghij" || text.Truncated {
		t.Errorf("at the cap: text = %+v, body %q", text, body)
	}
	text, body = mustExtract(t, p, typeTextPlain, []byte("abcdefghijk"), TextOptions{MaxBytes: 10})
	if body != "abcdefghij" || !text.Truncated {
		t.Errorf("one over: text = %+v, body %q", text, body)
	}
	// Invalid bytes that become a replacement character count at its size.
	text, body = mustExtract(t, p, typeTextPlain, []byte("abcdefgh\xff\xff"), TextOptions{MaxBytes: 10})
	if body != "abcdefgh" || !text.Truncated {
		t.Errorf("replacement past the cap: text = %+v, body %q", text, body)
	}
}

func TestExtractTextCapsLargeTextAtTheDefault(t *testing.T) {
	t.Parallel()
	skipShort(t)
	big := bytes.Repeat([]byte("a"), maxTextBytes+1024)
	text, _ := mustExtract(t, textProcessor(t, noToolTypes), typeTextPlain, big, TextOptions{})
	if !text.Truncated || text.Bytes != maxTextBytes {
		t.Errorf("text = %+v, want %d bytes, truncated", text, maxTextBytes)
	}
}

func TestExtractTextRefusesBadOptions(t *testing.T) {
	t.Parallel()
	p := textProcessor(t, noToolTypes)
	for name, opts := range map[string]TextOptions{
		"negative MaxBytes":      {MaxBytes: -1},
		"MaxBytes over ceiling":  {MaxBytes: maxTextBytes + 1},
		"negative CPUTime":       {Limits: TextLimits{CPUTime: -time.Second}},
		"fractional CPUTime":     {Limits: TextLimits{CPUTime: 1500 * time.Millisecond}},
		"negative WallTime":      {Limits: TextLimits{WallTime: -1}},
		"negative AddressSpace":  {Limits: TextLimits{AddressSpace: -1}},
		"AddressSpace too small": {Limits: TextLimits{AddressSpace: 1 << 20}},
	} {
		if _, _, err := extractBytes(t, p, typeTextPlain, []byte("x"), opts); !errors.Is(err, ErrInvalidRequest) {
			t.Errorf("%s: err = %v, want ErrInvalidRequest", name, err)
		}
	}
	file := writeFile(t, "content", []byte("x"))
	full := t.TempDir()
	if err := os.WriteFile(filepath.Join(full, "other"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for name, dir := range map[string]string{"a directory with a file": full, "a missing directory": filepath.Join(full, "missing")} {
		if _, _, err := p.ExtractText(context.Background(), file, dir, TextOptions{Type: typeTextPlain}); !errors.Is(err, ErrInvalidRequest) {
			t.Errorf("%s: err = %v, want ErrInvalidRequest", name, err)
		}
	}
	if _, _, err := p.ExtractText(context.Background(), t.TempDir(), t.TempDir(), TextOptions{Type: typeTextPlain}); !errors.Is(err, ErrInvalidRequest) {
		t.Errorf("a directory as the input: err = %v, want ErrInvalidRequest", err)
	}
}

func TestExtractTextRefusesAnOversizedInput(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "big")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(maxTextInputBytes + 1); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	p := textProcessor(t, noToolTypes)
	if _, _, err := p.ExtractText(context.Background(), path, t.TempDir(), TextOptions{Type: typeTextPlain}); !errors.Is(err, ErrTooLarge) {
		t.Errorf("err = %v, want ErrTooLarge", err)
	}
	small := stubProcessor(t, Config{TextTypes: []string{typeTextPlain}, Caps: Caps{MaxInputBytes: 4}})
	if _, _, err := extractBytes(t, small, typeTextPlain, []byte("more than four"), TextOptions{}); !errors.Is(err, ErrTooLarge) {
		t.Errorf("over Caps.MaxInputBytes: err = %v, want ErrTooLarge", err)
	}
}

func TestExtractTextOnAClosedProcessor(t *testing.T) {
	t.Parallel()
	p := textProcessor(t, noToolTypes)
	_ = p.Close()
	if _, _, err := extractBytes(t, p, typeTextPlain, []byte("x"), TextOptions{}); !errors.Is(err, ErrClosed) {
		t.Errorf("err = %v, want ErrClosed", err)
	}
}

func TestExtractTextStopsAtItsContextAndWallLimit(t *testing.T) {
	t.Parallel()
	p := textProcessor(t, noToolTypes)
	path := writeFile(t, "content", []byte("text"))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	dir := t.TempDir()
	if _, _, err := p.ExtractText(ctx, path, dir, TextOptions{Type: typeTextPlain}); !errors.Is(err, context.Canceled) {
		t.Errorf("a cancelled context: err = %v, want context.Canceled", err)
	}
	_, _, err := p.ExtractText(context.Background(), path, dir, TextOptions{Type: typeTextPlain, Limits: TextLimits{WallTime: time.Nanosecond}})
	if !errors.Is(err, ErrTimeLimit) {
		t.Errorf("a spent wall limit: err = %v, want ErrTimeLimit", err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("failed calls left %d entries", len(entries))
	}
}

func TestExtractTextRunsConcurrentCalls(t *testing.T) {
	t.Parallel()
	p := textProcessor(t, noToolTypes)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			want := fmt.Sprintf("call %d", i)
			if _, body, err := extractBytes(t, p, typeTextPlain, []byte(want), TextOptions{}); err != nil || body != want {
				t.Errorf("call %d: body %q, err %v", i, body, err)
			}
		})
	}
	wg.Wait()
}

type zipPart struct{ name, content string }

func zipArchive(t *testing.T, entries ...zipPart) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		w, err := zw.Create(e.name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, e.content); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

const (
	xlsxTypes = `<Types><Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/></Types>`
	pptxTypes = `<Types><Override PartName="/ppt/presentation.xml" ContentType="application/vnd.openxmlformats-officedocument.presentationml.presentation.main+xml"/></Types>`
	docxTypes = `<Types><Override PartName="/word/document.xml" ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.document.main+xml"/></Types>`
)

func xlsxFile(t *testing.T, entries ...zipPart) []byte {
	return zipArchive(t, append([]zipPart{{"[Content_Types].xml", xlsxTypes}}, entries...)...)
}

func pptxFile(t *testing.T, entries ...zipPart) []byte {
	return zipArchive(t, append([]zipPart{{"[Content_Types].xml", pptxTypes}}, entries...)...)
}

func odfFile(t *testing.T, typ, content string) []byte {
	return zipArchive(t, zipPart{"mimetype", typ}, zipPart{"content.xml", content})
}

const sharedStrings = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<sst xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" count="2" uniqueCount="2">
<si><t>porcupine</t></si>
<si><t>sentinel</t></si>
</sst>`

const sheetOfSharedStrings = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">
<sheetData>
<row r="1">
<c r="A1" t="s"><v>0</v></c>
<c r="B1" t="s"><v>1</v></c>
</row>
</sheetData>
</worksheet>`

func TestExtractTextXLSXWithSharedStrings(t *testing.T) {
	t.Parallel()
	body := xlsxFile(t, zipPart{"xl/sharedStrings.xml", sharedStrings}, zipPart{"xl/worksheets/sheet1.xml", sheetOfSharedStrings})
	text, got := mustExtract(t, textProcessor(t, typeXLSX), typeXLSX, body, TextOptions{})
	if got != "porcupine\nsentinel" || text.Reader != "ooxml:xlsx" {
		t.Errorf("text = %+v, body %q", text, got)
	}
}

func TestExtractTextXLSXWithoutSharedStrings(t *testing.T) {
	t.Parallel()
	sheet := `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">
<sheetData><row r="1">
<c r="A1" t="inlineStr"><is><t>porcupine</t></is></c>
<c r="B1"><v>42</v></c>
</row></sheetData>
</worksheet>`
	_, got := mustExtract(t, textProcessor(t, typeXLSX), typeXLSX, xlsxFile(t, zipPart{"xl/worksheets/sheet1.xml", sheet}), TextOptions{})
	if got != "porcupine\n42" {
		t.Errorf("body = %q, want the inline string and the literal", got)
	}
}

func inlineSheet(text string) string {
	return `<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetData><row r="1"><c r="A1" t="inlineStr"><is><t>` + text + `</t></is></c></row></sheetData></worksheet>`
}

func TestExtractTextXLSXReadsSheetsInNameOrder(t *testing.T) {
	t.Parallel()
	body := xlsxFile(t, zipPart{"xl/worksheets/sheet2.xml", inlineSheet("zulu")}, zipPart{"xl/worksheets/sheet1.xml", inlineSheet("alpha")})
	p := textProcessor(t, typeXLSX)
	_, first := mustExtract(t, p, typeXLSX, body, TextOptions{})
	_, second := mustExtract(t, p, typeXLSX, body, TextOptions{})
	if first != "alpha\nzulu" || first != second {
		t.Errorf("bodies %q and %q, want sheet1 before sheet2 both times", first, second)
	}
}

func TestExtractTextPPTXIncludesSlidesAndNotes(t *testing.T) {
	t.Parallel()
	run := func(text string) string {
		return `<p:sld xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main" xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main"><p:cSld><p:spTree><p:sp><p:txBody><a:p><a:r><a:t>` + text + `</a:t></a:r></a:p></p:txBody></p:sp></p:spTree></p:cSld></p:sld>`
	}
	body := pptxFile(t, zipPart{"ppt/notesSlides/notesSlide1.xml", run("sentinel notes")}, zipPart{"ppt/slides/slide1.xml", run("porcupine")})
	text, got := mustExtract(t, textProcessor(t, typePPTX), typePPTX, body, TextOptions{})
	if got != "porcupine\nsentinel notes" || text.Reader != "ooxml:pptx" {
		t.Errorf("text = %+v, body %q", text, got)
	}
}

func TestExtractTextODF(t *testing.T) {
	t.Parallel()
	const content = `<?xml version="1.0" encoding="UTF-8"?>
<office:document-content xmlns:office="urn:oasis:names:tc:opendocument:xmlns:office:1.0" xmlns:text="urn:oasis:names:tc:opendocument:xmlns:text:1.0">
<office:body><office:spreadsheet><text:p>porcupine <text:span>sentinel</text:span></text:p><text:p>  </text:p><text:p>second</text:p></office:spreadsheet></office:body>
</office:document-content>`
	p := textProcessor(t, typeODS, typeODP)
	for typ, reader := range map[string]string{typeODS: "odf:ods", typeODP: "odf:odp"} {
		text, got := mustExtract(t, p, typ, odfFile(t, typ, content), TextOptions{})
		if got != "porcupine sentinel\nsecond" || text.Reader != reader {
			t.Errorf("%s: text = %+v, body %q", typ, text, got)
		}
	}
	if _, _, err := extractBytes(t, p, typeODS, zipArchive(t, zipPart{"mimetype", typeODS}), TextOptions{}); !errors.Is(err, ErrMalformed) || errors.Is(err, ErrUnsupportedType) {
		t.Errorf("a package with no content.xml: err = %v, want ErrMalformed", err)
	}
}

func TestExtractTextEMLTakesThePlainPartOfAnAlternative(t *testing.T) {
	t.Parallel()
	raw := "Subject: quarterly notes\r\nFrom: alice@example.com\r\nTo: bob@example.com\r\nMIME-Version: 1.0\r\n" +
		"Content-Type: multipart/alternative; boundary=\"BOUNDARY\"\r\n\r\n" +
		"--BOUNDARY\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nporcupine sentinel plain body\r\n" +
		"--BOUNDARY\r\nContent-Type: text/html; charset=utf-8\r\n\r\n<html><body>porcupine sentinel html alternative</body></html>\r\n" +
		"--BOUNDARY--\r\n"
	text, got := mustExtract(t, textProcessor(t, typeEML), typeEML, []byte(raw), TextOptions{})
	want := "Subject: quarterly notes\nFrom: alice@example.com\nTo: bob@example.com\nporcupine sentinel plain body"
	if got != want || text.Reader != "eml" {
		t.Errorf("text = %+v, body %q, want %q", text, got, want)
	}
}

func TestExtractTextEMLDecodesTransferEncodings(t *testing.T) {
	t.Parallel()
	p := textProcessor(t, typeEML)
	for name, c := range map[string]struct{ header, body, want string }{
		"base64":           {"Content-Transfer-Encoding: base64\r\n", "cG9yY3VwaW5lIHNlbnRpbmVs\r\n", "porcupine sentinel"},
		"quoted-printable": {"Content-Transfer-Encoding: quoted-printable\r\n", "caf=C3=A9 porcupine\r\n", "café porcupine\r\n"},
		"no Content-Type":  {"", "plain text\r\n", "plain text\r\n"},
	} {
		raw := "Subject: s\r\n" + c.header + "\r\n" + c.body
		_, got := mustExtract(t, p, typeEML, []byte(raw), TextOptions{})
		if got != "Subject: s\n"+c.want {
			t.Errorf("%s: body = %q, want %q after the subject", name, got, c.want)
		}
	}
}

func TestExtractTextEMLNestedMultipartAndAttachments(t *testing.T) {
	t.Parallel()
	raw := "Subject: nested\r\nContent-Type: multipart/mixed; boundary=\"OUTER\"\r\n\r\n" +
		"--OUTER\r\nContent-Type: multipart/alternative; boundary=\"INNER\"\r\n\r\n" +
		"--INNER\r\nContent-Type: text/plain\r\n\r\ninner plain\r\n--INNER--\r\n" +
		"--OUTER\r\nContent-Type: application/pdf\r\nContent-Transfer-Encoding: base64\r\n\r\nJVBERi0=\r\n" +
		"--OUTER\r\nContent-Type: text/plain\r\n\r\nsecond plain\r\n--OUTER--\r\n"
	_, got := mustExtract(t, textProcessor(t, typeEML), typeEML, []byte(raw), TextOptions{})
	if got != "Subject: nested\ninner plain\nsecond plain" {
		t.Errorf("body = %q", got)
	}
}

func TestExtractTextEMLFailures(t *testing.T) {
	t.Parallel()
	p := textProcessor(t, typeEML)
	for name, raw := range map[string]string{
		"no headers":        "\x00\x01 not a message",
		"multipart without": "Subject: s\r\nContent-Type: multipart/mixed\r\n\r\nbody",
	} {
		if _, _, err := extractBytes(t, p, typeEML, []byte(raw), TextOptions{}); !errors.Is(err, ErrMalformed) {
			t.Errorf("%s: err = %v, want ErrMalformed", name, err)
		}
	}
}

// A part of a message is read to the cap and a few bytes more, never whole.
func TestExtractTextEMLBoundsAPart(t *testing.T) {
	t.Parallel()
	raw := "Subject: s\r\n\r\n" + strings.Repeat("a", 5000)
	text, got := mustExtract(t, textProcessor(t, typeEML), typeEML, []byte(raw), TextOptions{MaxBytes: 100})
	if !text.Truncated || text.Bytes != 100 || !strings.HasPrefix(got, "Subject: s\naaaa") {
		t.Errorf("text = %+v, body %q", text, got)
	}
}

func TestExtractTextChecksTheBytesAgainstTheType(t *testing.T) {
	t.Parallel()
	p := textProcessor(t, typeXLSX, typePPTX, typeODS, typeODP)
	xlsx := xlsxFile(t, zipPart{"xl/worksheets/sheet1.xml", inlineSheet("x")})
	pptx := pptxFile(t)
	for name, c := range map[string]struct {
		typ  string
		data []byte
	}{
		"not a zip":                 {typeXLSX, []byte("plain text")},
		"empty":                     {typePPTX, nil},
		"a word package as xlsx":    {typeXLSX, zipArchive(t, zipPart{"[Content_Types].xml", docxTypes})},
		"an xlsx as pptx":           {typePPTX, xlsx},
		"a pptx as xlsx":            {typeXLSX, pptx},
		"no content types":          {typeXLSX, zipArchive(t, zipPart{"xl/worksheets/sheet1.xml", inlineSheet("x")})},
		"another package as ods":    {typeODS, odfFile(t, "application/vnd.oasis.opendocument.text", "<x/>")},
		"an ods as odp":             {typeODP, odfFile(t, typeODS, "<x/>")},
		"no mimetype entry":         {typeODS, zipArchive(t, zipPart{"content.xml", "<x/>"})},
		"a package with a bad type": {typeODS, zipArchive(t, zipPart{"mimetype", "text/plain"})},
	} {
		if _, _, err := extractBytes(t, p, c.typ, c.data, TextOptions{}); !errors.Is(err, ErrUnsupportedType) {
			t.Errorf("%s: err = %v, want ErrUnsupportedType", name, err)
		}
	}
	for name, content := range map[string]string{
		"macro-enabled": strings.ReplaceAll(xlsxTypes, "sheet.main", "sheet.macroEnabled.main"),
		"template":      strings.ReplaceAll(xlsxTypes, "sheet.main", "template.main"),
	} {
		if _, _, err := extractBytes(t, p, typeXLSX, zipArchive(t, zipPart{"[Content_Types].xml", content}), TextOptions{}); err != nil {
			t.Errorf("%s package: %v", name, err)
		}
	}
}

// The decompression guard is tested with an XML text node that is well
// formed throughout, so that only the byte budget can stop it: an invalid
// document would fail the decoder with or without the guard.
func TestExtractTextRefusesAZipBomb(t *testing.T) {
	t.Parallel()
	skipShort(t)
	path := filepath.Join(t.TempDir(), "bomb.xlsx")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	zw.RegisterCompressor(zip.Deflate, func(w io.Writer) (io.WriteCloser, error) { return stdflate.NewWriter(w, stdflate.BestSpeed) })
	for _, e := range []zipPart{{"[Content_Types].xml", xlsxTypes}} {
		w, err := zw.Create(e.name)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(w, e.content)
	}
	w, err := zw.Create("xl/sharedStrings.xml")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><sst><si><t>`)
	chunk := bytes.Repeat([]byte("a"), 1<<20)
	for written := int64(0); written < maxZipBytes+int64(len(chunk)); written += int64(len(chunk)) {
		if _, err := w.Write(chunk); err != nil {
			t.Fatal(err)
		}
	}
	_, _ = io.WriteString(w, `</t></si></sst>`)
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	if info, _ := os.Stat(path); info.Size() >= maxTextInputBytes {
		t.Fatalf("fixture is %d bytes: the input limit, not the decompression guard, would refuse it", info.Size())
	}
	dir := t.TempDir()
	_, _, err = textProcessor(t, typeXLSX).ExtractText(context.Background(), path, dir, TextOptions{Type: typeXLSX})
	if !errors.Is(err, ErrTooLarge) || !strings.Contains(err.Error(), "decompress") {
		t.Fatalf("err = %v, want ErrTooLarge from the decompression guard", err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("the failed call left %d entries", len(entries))
	}
}

// readBounded reads r to its end in at most 100 reads, so that a reader that
// never ends fails the test instead of hanging it.
func readBounded(r io.Reader) ([]byte, error) {
	var out []byte
	buf := make([]byte, 64)
	for range 100 {
		n, err := r.Read(buf)
		out = append(out, buf[:n]...)
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return out, err
		}
	}
	return out, errors.New("the reader did not end in 100 reads")
}

// Entries that each fit the allowance but not together are refused: a budget
// per entry would let a bomb split over many parts through.
func TestZipBudgetIsSharedAcrossEntries(t *testing.T) {
	t.Parallel()
	archive := zipArchive(t, zipPart{"one", strings.Repeat("a", 32)}, zipPart{"two", strings.Repeat("b", 32)})
	zr, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil {
		t.Fatal(err)
	}
	budget := &zipBudget{ctx: context.Background(), remaining: 48}
	first, err := budget.open(zr.File[0])
	if err != nil {
		t.Fatal(err)
	}
	if _, err := readBounded(first); err != nil {
		t.Fatalf("the first entry fits the allowance alone: %v", err)
	}
	second, err := budget.open(zr.File[1])
	if err != nil {
		t.Fatal(err)
	}
	if _, err := readBounded(second); !errors.Is(err, ErrTooLarge) {
		t.Errorf("second entry: err = %v, want ErrTooLarge", err)
	}
}

func TestExtractTextRefusesAZipOfTooManyEntries(t *testing.T) {
	t.Parallel()
	entries := []zipPart{{"[Content_Types].xml", xlsxTypes}}
	for i := range maxZipEntries {
		entries = append(entries, zipPart{fmt.Sprintf("xl/worksheets/s%05d.xml", i), ""})
	}
	_, _, err := extractBytes(t, textProcessor(t, typeXLSX), typeXLSX, zipArchive(t, entries...), TextOptions{})
	if !errors.Is(err, ErrTooLarge) || !strings.Contains(err.Error(), "entries") {
		t.Errorf("err = %v, want ErrTooLarge for the entry count", err)
	}
	at := entries[:maxZipEntries]
	if _, _, err := extractBytes(t, textProcessor(t, typeXLSX), typeXLSX, zipArchive(t, at...), TextOptions{}); err != nil {
		t.Errorf("a package at the entry limit: %v", err)
	}
}

func TestExtractTextOfIllFormedXMLIsMalformed(t *testing.T) {
	t.Parallel()
	p := textProcessor(t, typeXLSX, typePPTX, typeODS)
	for name, c := range map[string]struct {
		typ  string
		data []byte
	}{
		"xlsx sheet":  {typeXLSX, xlsxFile(t, zipPart{"xl/worksheets/sheet1.xml", "<worksheet><c></worksheet>"})},
		"xlsx shared": {typeXLSX, xlsxFile(t, zipPart{"xl/sharedStrings.xml", "<sst><si></sst>"})},
		"pptx slide":  {typePPTX, pptxFile(t, zipPart{"ppt/slides/slide1.xml", "<p:sld><a:t>x</p:sld>"})},
		"ods content": {typeODS, odfFile(t, typeODS, "<office:x><text:p>x</office:x>")},
	} {
		if _, _, err := extractBytes(t, p, c.typ, c.data, TextOptions{}); !errors.Is(err, ErrMalformed) {
			t.Errorf("%s: err = %v, want ErrMalformed", name, err)
		}
	}
}

// eocd returns the end-of-central-directory record of a zip with no entries
// but the counts given, after pad bytes of nothing.
func eocd(pad int, entries uint16, dirBytes uint32) []byte {
	out := make([]byte, pad, pad+zipEOCDLen)
	rec := make([]byte, zipEOCDLen)
	binary.LittleEndian.PutUint32(rec, zipEOCDSig)
	binary.LittleEndian.PutUint16(rec[8:], entries)
	binary.LittleEndian.PutUint16(rec[10:], entries)
	binary.LittleEndian.PutUint32(rec[12:], dirBytes)
	return append(out, rec...)
}

// zip64Tail returns a zip64 end-of-central-directory record claiming entries
// and dirBytes, its locator and an end record that points to them.
func zip64Tail(entries, dirBytes uint64) []byte {
	rec := make([]byte, zip64EOCDMinLen)
	binary.LittleEndian.PutUint32(rec, zip64EOCDSig)
	binary.LittleEndian.PutUint64(rec[4:], zip64EOCDMinLen-12)
	binary.LittleEndian.PutUint64(rec[24:], entries)
	binary.LittleEndian.PutUint64(rec[32:], entries)
	binary.LittleEndian.PutUint64(rec[40:], dirBytes)
	loc := make([]byte, zip64LocatorLen)
	binary.LittleEndian.PutUint32(loc, zip64LocatorSig)
	binary.LittleEndian.PutUint64(loc[8:], 0)
	binary.LittleEndian.PutUint32(loc[16:], 1)
	end := eocd(0, 0xffff, 0xffffffff)
	return append(append(rec, loc...), end...)
}

// A directory that declares more entries than the limit is refused from its
// end record, before the directory is read: the file here has no directory,
// so a reader that went on to read it would fail another way and allocate
// for the entries it claimed.
func TestExtractTextRefusesADirectoryThatDeclaresTooManyEntries(t *testing.T) {
	// Not parallel: the allocation is read from the whole process.
	p := textProcessor(t, typeXLSX)
	for name, data := range map[string][]byte{
		"zip, 65534 entries":        eocd(100, 65534, 100),
		"zip64, 3 million entries":  zip64Tail(3_000_000, 1000),
		"zip, a huge directory":     eocd(100, 5, 1<<30),
		"zip64, a huge directory":   zip64Tail(5, 1<<40),
		"a record far from the end": append(eocd(0, 60000, 100), make([]byte, 60000)...),
	} {
		path := writeFile(t, "content", data)
		dir := t.TempDir()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		_, _, err := p.ExtractText(context.Background(), path, dir, TextOptions{Type: typeXLSX})
		runtime.ReadMemStats(&after)
		if !errors.Is(err, ErrTooLarge) {
			t.Errorf("%s: err = %v, want ErrTooLarge", name, err)
		}
		if used := after.TotalAlloc - before.TotalAlloc; used > 1<<20 {
			t.Errorf("%s: the refusal allocated %d bytes", name, used)
		}
	}
	for name, data := range map[string][]byte{"no end record": make([]byte, 100), "shorter than one": {1, 2, 3}, "empty": nil} {
		if _, _, err := extractBytes(t, p, typeXLSX, data, TextOptions{}); !errors.Is(err, ErrUnsupportedType) {
			t.Errorf("%s: err = %v, want ErrUnsupportedType", name, err)
		}
	}
}

// A directory whose end record wraps its count is refused before it is read.
// The reader counts the records it finds against the declared count only
// modulo 65536, so a zip64 record that declares one entry over a directory of
// 65,537 is read whole by it.
func TestZipDirectoryCheckRefusesACountThatWraps(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for range 1 << 16 {
		if _, err := zw.CreateRaw(&zip.FileHeader{Name: "a", Method: zip.Store}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := zw.CreateRaw(&zip.FileHeader{Name: "[Content_Types].xml", Method: zip.Store}); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	data := buf.Bytes()
	rec := bytes.LastIndex(data, []byte{0x50, 0x4b, 0x06, 0x06})
	binary.LittleEndian.PutUint64(data[rec+24:], 1)
	binary.LittleEndian.PutUint64(data[rec+32:], 1)
	binary.LittleEndian.PutUint64(data[rec+40:], 100)
	if zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data))); err != nil || len(zr.File) != 1<<16+1 {
		t.Fatalf("the fixture is not read whole by archive/zip: %v", err)
	}
	if err := checkZipDirectory(bytes.NewReader(data), int64(len(data))); !errors.Is(err, ErrTooLarge) {
		t.Errorf("err = %v, want ErrTooLarge before the directory is read", err)
	}
}

// failingReaderAt fails every read that reaches from with err.
type failingReaderAt struct {
	r    io.ReaderAt
	from int64
	err  error
}

func (f failingReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if off+int64(len(p)) > f.from {
		return 0, f.err
	}
	return f.r.ReadAt(p, off)
}

// An input that cannot be read is not a malformed file: the operating
// system's error is the host's, and a retry may succeed.
func TestInProcessReadFailuresAreNotMalformed(t *testing.T) {
	t.Parallel()
	pkg := xlsxFile(t, zipPart{"xl/worksheets/sheet1.xml", inlineSheet("x")})
	if err := checkZipDirectory(failingReaderAt{bytes.NewReader(pkg), 0, syscall.EIO}, int64(len(pkg))); errors.Is(err, ErrMalformed) || !errors.Is(err, syscall.EIO) {
		t.Errorf("zip end record: err = %v, want the I/O error and not ErrMalformed", err)
	}
	msg := []byte("Subject: s\r\n\r\nbody")
	err := parseEML(context.Background(), failingReaderAt{bytes.NewReader(msg), 0, syscall.EIO}, int64(len(msg)), io.Discard, parseOptions{maxText: 100})
	if errors.Is(err, ErrMalformed) || !errors.Is(err, syscall.EIO) {
		t.Errorf("message: err = %v, want the I/O error and not ErrMalformed", err)
	}
}

// A file changed while it is read is reported as changed, not as the parse
// failure the change caused.
func TestExtractTextReportsAChangedInputBeforeAParseError(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		typ  string
		data []byte
	}{
		"message":  {typeEML, []byte("Subject: s\r\nContent-Type: multipart/mixed\r\n\r\nbody")},
		"workbook": {typeXLSX, xlsxFile(t, zipPart{"xl/worksheets/sheet1.xml", "<worksheet><c></worksheet>"})},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := textProcessor(t, c.typ)
			path := writeFile(t, "content", c.data)
			p.beforeRead = func() {
				f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
				if err != nil {
					t.Error(err)
					return
				}
				_, _ = f.WriteString("changed")
				_ = f.Close()
			}
			_, _, err := p.ExtractText(context.Background(), path, t.TempDir(), TextOptions{Type: c.typ})
			if !errors.Is(err, ErrInputChanged) || errors.Is(err, ErrMalformed) {
				t.Errorf("err = %v, want ErrInputChanged", err)
			}
		})
	}
}

// The reads of a zip's directory are bounded whatever its end record says,
// and the reads of its entries are not.
func TestDirLimitBoundsOnlyTheDirectory(t *testing.T) {
	t.Parallel()
	l := &dirLimit{r: bytes.NewReader(make([]byte, 100)), left: 40}
	buf := make([]byte, 30)
	if _, err := l.ReadAt(buf, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := l.ReadAt(buf, 30); !errors.Is(err, ErrTooLarge) {
		t.Errorf("a read past the budget: err = %v, want ErrTooLarge", err)
	}
	l.done = true
	if _, err := l.ReadAt(buf, 60); err != nil {
		t.Errorf("a read after the directory: %v", err)
	}
}

// A zip after other bytes, as in a self-extracting archive or a file that
// embeds one, has a directory offset relative to its own start, which
// archive/zip corrects for. The span of its directory is not the prefix.
func TestZipDirectoryCheckAllowsAPrefix(t *testing.T) {
	t.Parallel()
	pkg := xlsxFile(t, zipPart{"xl/worksheets/sheet1.xml", inlineSheet("porcupine")})
	data := append(bytes.Repeat([]byte{'x'}, 500_000), pkg...)
	if zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data))); err != nil || len(zr.File) != 2 {
		t.Fatalf("archive/zip does not read the fixture: %v", err)
	}
	if err := checkZipDirectory(bytes.NewReader(data), int64(len(data))); err != nil {
		t.Errorf("err = %v, want the package admitted as archive/zip admits it", err)
	}
}

// A zip64 end record that cannot be read is a read failure, not a directory
// that declares too many entries.
func TestZipDirectoryCheckSurfacesAZip64ReadFailure(t *testing.T) {
	t.Parallel()
	data := zip64Tail(5, 100)
	in := readFunc(func(p []byte, off int64) (int, error) {
		if len(p) == zip64EOCDMinLen {
			return 0, syscall.EIO
		}
		return bytes.NewReader(data).ReadAt(p, off)
	})
	if err := checkZipDirectory(in, int64(len(data))); !errors.Is(err, syscall.EIO) || errors.Is(err, ErrTooLarge) {
		t.Errorf("err = %v, want the I/O error", err)
	}
	if err := checkZipDirectory(bytes.NewReader(data), int64(len(data))); err != nil {
		t.Errorf("the same record, readable: %v", err)
	}
}

type readFunc func(p []byte, off int64) (int, error)

func (f readFunc) ReadAt(p []byte, off int64) (int, error) { return f(p, off) }
