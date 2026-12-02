package media

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"unicode/utf16"
	"unicode/utf8"
)

var textTools = []string{"pdftotext", "pandoc", "lynx", "catdoc", "catppt", "xls2csv"}

// toolTextProcessor returns a Processor over the real tools that reads every
// type TextTypes lists.
func toolTextProcessor(t *testing.T) *Processor {
	t.Helper()
	requireTools(t, textTools...)
	return requireProcessorWith(t, Config{TextTypes: TextTypes()})
}

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "text", name))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestTextToolsAreResolvedOnlyForTheTypesNamed(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		types []string
		tools []string
	}{
		{nil, nil},
		{[]string{typeXLSX, typeEML}, nil},
		{[]string{typePDF}, []string{"pdftotext"}},
		{[]string{typeDOCX, typeRTF}, []string{"pandoc"}},
		{[]string{typeHTML, typeXHTML}, []string{"lynx"}},
		{[]string{typeDOC, typePPT, typeXLS}, []string{"catdoc", "catppt", "xls2csv"}},
	} {
		d, err := deriveProcessor(Config{TextTypes: c.types})
		if err != nil {
			t.Fatal(err)
		}
		base, _ := deriveProcessor(Config{})
		got := slices.Sorted(slices.Values(d.toolNames[len(base.toolNames):]))
		if strings.Join(got, ",") != strings.Join(c.tools, ",") || d.confines != (len(c.tools) > 0) {
			t.Errorf("%v: extra tools %v, confines %v; want %v", c.types, got, d.confines, c.tools)
		}
	}
	if d, _ := deriveProcessor(Config{RenderTypes: []string{typePDF}}); !d.confines {
		t.Error("a Processor that renders confines nothing")
	}
}

func TestExtractTextPDF(t *testing.T) {
	t.Parallel()
	p := toolTextProcessor(t)
	data, err := os.ReadFile("testdata/pdf/base14-two-pages.pdf")
	if err != nil {
		t.Fatal(err)
	}
	text, body := mustExtract(t, p, typePDF, data, TextOptions{})
	if !strings.Contains(body, "Hello Helvetica") || text.Reader != "pdftotext" {
		t.Errorf("text = %+v, body %q", text, body)
	}
	if _, _, err := extractBytes(t, p, typePDF, []byte("not a pdf"), TextOptions{}); !errors.Is(err, ErrUnsupportedType) {
		t.Errorf("text as a PDF: err = %v, want ErrUnsupportedType", err)
	}
	var te *ToolError
	if encrypted, err := os.ReadFile("testdata/pdf/encrypted-user-password.pdf"); err != nil {
		t.Fatal(err)
	} else if _, _, err := extractBytes(t, p, typePDF, encrypted, TextOptions{}); !errors.As(err, &te) {
		t.Errorf("an encrypted PDF: err = %v, want a *ToolError", err)
	}
}

func TestExtractTextPandocFormats(t *testing.T) {
	t.Parallel()
	p := toolTextProcessor(t)
	for _, c := range []struct{ typ, file, reader string }{
		{typeDOCX, "sample.docx", "pandoc:docx"},
		{typeODT, "sample.odt", "pandoc:odt"},
		{typeEPUB, "sample.epub", "pandoc:epub"},
		{typeRTF, "sample.rtf", "pandoc:rtf"},
		{"text/rtf", "sample.rtf", "pandoc:rtf"},
		{typeIPYNB, "sample.ipynb", "pandoc:ipynb"},
		{"text/x-tex", "sample.tex", "pandoc:latex"},
		{"application/x-latex", "sample.tex", "pandoc:latex"},
		{"application/docbook+xml", "sample.docbook", "pandoc:docbook"},
		{"application/x-fictionbook+xml", "sample.fb2", "pandoc:fb2"},
	} {
		t.Run(c.reader+" "+c.typ, func(t *testing.T) {
			text, body := mustExtract(t, p, c.typ, fixture(t, c.file), TextOptions{})
			if !strings.Contains(body, "porcupine sentinel") || text.Reader != c.reader || text.Chars == 0 {
				t.Errorf("text = %+v, body %q", text, body)
			}
		})
	}
}

// A reader that runs away is stopped by the heap ceiling, with the runtime's
// own message. Pandoc's markdown reader backtracks without end on a binary
// file, which is what its explicit formats keep an input from reaching; the
// test gives it that file under the call's ceiling, 256 MiB, to see the
// ceiling hold. It runs in the sandbox, so a ceiling that failed to apply
// would end at the address space limit instead.
func TestPandocHeapCeilingStopsARunaway(t *testing.T) {
	t.Parallel()
	p := toolTextProcessor(t)
	limits, err := TextLimits{AddressSpace: 2 << 30, WallTime: 60e9}.resolve(p.res)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(writeFile(t, "content", fixture(t, "sample.docx")))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	info, _ := f.Stat()
	sink, err := newTextSink(filepath.Join(t.TempDir(), "out"), 1<<20, func() {})
	if err != nil {
		t.Fatal(err)
	}
	var m meter
	err = p.runTextTool(context.Background(), &m, pandocReader("markdown", nil), f, f.Name(), idOf(info), limits, sink)
	var te *ToolError
	if !errors.As(err, &te) || te.ExitCode != 251 || !strings.Contains(string(te.Stderr), "Heap exhausted") {
		t.Fatalf("err = %v (stderr %q), want pandoc's exit 251 with its heap message", err, Stderr(err))
	}
	if !strings.Contains(string(te.Stderr), "256 MB") {
		t.Errorf("stderr %q does not name the 256 MB ceiling", te.Stderr)
	}
	if m.usage.MaxRSS > 1<<30 {
		t.Errorf("the run peaked at %d bytes, over the ceiling's reach", m.usage.MaxRSS)
	}
}

// The heap ceiling is on every pandoc run, whether or not the Processor
// sandboxes or confines it, and is never zero, which pandoc reads as none.
func TestPandocRunsAlwaysCarryAFiniteHeapCeiling(t *testing.T) {
	t.Parallel()
	for name, cfg := range map[string]Config{
		"default":     {TextTypes: []string{typeDOCX}},
		"unsandboxed": {TextTypes: []string{typeDOCX}, Unsandboxed: true},
		"small":       {TextTypes: []string{typeDOCX}, Resources: Resources{Memory: 1 << 20, Map: 1 << 20}},
		"huge":        {TextTypes: []string{typeDOCX}, Resources: Resources{Memory: 1 << 62, Map: 1 << 62}},
	} {
		for _, space := range []int64{0, 2 << 30, 1 << 40} {
			var argv []string
			p := argvProcessor(t, cfg, func(_ context.Context, spec runSpec, _, _ io.Writer) (toolResult, error) {
				argv = spec.Args
				return toolResult{}, nil
			})
			dir := t.TempDir()
			_, _, err := p.ExtractText(context.Background(), writeFile(t, "content", fixture(t, "sample.docx")), dir,
				TextOptions{Type: typeDOCX, Limits: TextLimits{AddressSpace: space}})
			if err != nil {
				t.Fatalf("%s, %d: %v", name, space, err)
			}
			if len(argv) < 5 || argv[0] != "+RTS" || !strings.HasPrefix(argv[1], "-M") || argv[2] != "-RTS" {
				t.Fatalf("%s, %d: argv %q has no +RTS -M... -RTS first", name, space, argv)
			}
			n, err := parseGHCSize(argv[1][2:])
			if err != nil || n == 0 || n > 1<<30 {
				t.Errorf("%s, %d: %q is not a finite ceiling of at most 1 GiB (%v)", name, space, argv[1], err)
			}
		}
	}
}

func TestHeapCeiling(t *testing.T) {
	t.Parallel()
	for in, want := range map[uint64]string{
		8 << 30:        "1g",
		2 << 30:        "256m",
		1 << 40:        "1g",
		math.MaxUint64: "1g",
		3 << 23:        "3m",
		5 << 13:        "5k",
		8000:           "1000",
	} {
		if got, err := heapCeiling(in); err != nil || got != want {
			t.Errorf("heapCeiling(%d) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []uint64{0, 7} {
		if got, err := heapCeiling(in); err == nil {
			t.Errorf("heapCeiling(%d) = %q, want an error: zero is no ceiling to pandoc", in, got)
		}
	}
}

// parseGHCSize reads a size as the GHC runtime does.
func parseGHCSize(s string) (uint64, error) {
	mult := uint64(1)
	switch {
	case strings.HasSuffix(s, "g"):
		mult, s = 1<<30, strings.TrimSuffix(s, "g")
	case strings.HasSuffix(s, "m"):
		mult, s = 1<<20, strings.TrimSuffix(s, "m")
	case strings.HasSuffix(s, "k"):
		mult, s = 1<<10, strings.TrimSuffix(s, "k")
	}
	n, err := strconv.ParseUint(s, 10, 64)
	return n * mult, err
}

func TestExtractTextLynx(t *testing.T) {
	t.Parallel()
	p := toolTextProcessor(t)
	t.Run("not tag soup", func(t *testing.T) {
		text, body := mustExtract(t, p, typeHTML, []byte("<html><body><h1>Heading</h1><p>porcupine sentinel</p></body></html>"), TextOptions{})
		if text.Reader != "lynx" || !strings.Contains(body, "porcupine sentinel") || strings.ContainsAny(body, "<>") {
			t.Errorf("text = %+v, body %q", text, body)
		}
	})
	t.Run("keeps UTF-8", func(t *testing.T) {
		const want = "café — 世界 · naïve"
		_, body := mustExtract(t, p, typeHTML, []byte("<html><body><p>"+want+"</p></body></html>"), TextOptions{})
		if !strings.Contains(body, want) || strings.ContainsRune(body, utf8.RuneError) {
			t.Errorf("body = %q, want %q", body, want)
		}
	})
	t.Run("does not wrap", func(t *testing.T) {
		sentence := strings.Repeat("a sentence far longer than seventy-four columns ", 4)
		_, body := mustExtract(t, p, typeXHTML, []byte("<html><body><p>"+sentence+"</p></body></html>"), TextOptions{})
		if !strings.Contains(body, strings.TrimSpace(sentence)) {
			t.Errorf("body = %q, want the sentence on one line", body)
		}
	})
	t.Run("drops script and style", func(t *testing.T) {
		html := `<html><head><script>var leakedScript = 1;</script><style>.leakedStyle { color: red }</style></head><body><p>porcupine sentinel</p></body></html>`
		_, body := mustExtract(t, p, typeHTML, []byte(html), TextOptions{})
		if !strings.Contains(body, "porcupine") || strings.Contains(body, "leaked") {
			t.Errorf("body = %q", body)
		}
	})
	t.Run("does not list links", func(t *testing.T) {
		_, body := mustExtract(t, p, typeHTML, []byte(`<html><body><a href="http://example.invalid/x">porcupine</a></body></html>`), TextOptions{})
		if strings.Contains(body, "example.invalid") {
			t.Errorf("body = %q lists the link", body)
		}
	})
}

func TestExtractTextLegacyOffice(t *testing.T) {
	t.Parallel()
	p := toolTextProcessor(t)
	text, body := mustExtract(t, p, typeDOC, fixture(t, "word97.doc"), TextOptions{})
	if text.Reader != "catdoc" || !strings.Contains(body, "porcupine sentinel word") {
		t.Errorf("doc: text = %+v, body %q", text, body)
	}
	text, body = mustExtract(t, p, typeXLS, fixture(t, "sheet97.xls"), TextOptions{})
	if text.Reader != "xls2csv" || !strings.Contains(body, `"porcupine","3"`) {
		t.Errorf("xls: text = %+v, body %q", text, body)
	}
	text, body = mustExtract(t, p, typePPT, fixture(t, "powerpoint97.ppt"), TextOptions{})
	if text.Reader != "catppt" || !strings.Contains(body, "porcupine sentinel slide") {
		t.Errorf("ppt: text = %+v, body %q", text, body)
	}
	// catppt writes non-ASCII slide text as UTF-8 whatever the locale. The
	// replacement has as many UTF-16 units as the text it replaces, so every
	// record and stream keeps its length.
	const wide = "porcupine café—世界· slide"
	encode := func(s string) []byte {
		var b []byte
		for _, u := range utf16.Encode([]rune(s)) {
			b = binary.LittleEndian.AppendUint16(b, u)
		}
		return b
	}
	deck := bytes.Replace(fixture(t, "powerpoint97.ppt"), encode("porcupine sentinel slide"), encode(wide), 1)
	text, body = mustExtract(t, p, typePPT, deck, TextOptions{})
	if text.Reader != "catppt" || !strings.Contains(body, wide) {
		t.Errorf("ppt (non-ASCII): text = %+v, body %q, want %q", text, body, wide)
	}
	// catppt reads only the slide list's text, not text inside drawing
	// shapes, which is where LibreOffice writes a slide's text.
	text, body = mustExtract(t, p, typePPT, fixture(t, "deck97.ppt"), TextOptions{})
	if text.Reader != "catppt" || body != "" {
		t.Errorf("ppt (drawing text): text = %+v, body %q; want empty", text, body)
	}
}

func TestExtractTextChecksTheBytesOfToolTypes(t *testing.T) {
	t.Parallel()
	p := toolTextProcessor(t)
	doc, xls, ppt := fixture(t, "word97.doc"), fixture(t, "sheet97.xls"), fixture(t, "deck97.ppt")
	rtf, docx := fixture(t, "sample.rtf"), fixture(t, "sample.docx")
	epub, odt := fixture(t, "sample.epub"), fixture(t, "sample.odt")
	for name, c := range map[string]struct {
		typ  string
		data []byte
	}{
		"text as rtf":          {typeRTF, []byte("plain")},
		"docx as rtf":          {"text/rtf", docx},
		"rtf as docx":          {typeDOCX, rtf},
		"odt as docx":          {typeDOCX, odt},
		"docx as odt":          {typeODT, docx},
		"docx as epub":         {typeEPUB, docx},
		"epub as odt":          {typeODT, epub},
		"a doc as xls":         {typeXLS, doc},
		"an xls as doc":        {typeDOC, xls},
		"a ppt as doc":         {typeDOC, ppt},
		"a doc as ppt":         {typePPT, doc},
		"text as doc":          {typeDOC, []byte("plain")},
		"a header-only OLE":    {typeDOC, doc[:8]},
		"a damaged OLE":        {typeDOC, append([]byte{0xd0, 0xcf, 0x11, 0xe0, 0xa1, 0xb1, 0x1a, 0xe1}, make([]byte, 600)...)},
		"an empty file as pdf": {typePDF, nil},
	} {
		if _, _, err := extractBytes(t, p, c.typ, c.data, TextOptions{}); !errors.Is(err, ErrUnsupportedType) {
			t.Errorf("%s: err = %v, want ErrUnsupportedType", name, err)
		}
	}
}

// The text is cut as it arrives, and the program is stopped once it is full.
func TestExtractTextStopsAProgramThatHasGivenEnough(t *testing.T) {
	t.Parallel()
	p := toolTextProcessor(t)
	html := "<html><body>" + strings.Repeat("<p>porcupine sentinel</p>", 200000) + "</body></html>"
	text, body := mustExtract(t, p, typeHTML, []byte(html), TextOptions{MaxBytes: 1000})
	if !text.Truncated || text.Bytes != 1000 || len(body) != 1000 {
		t.Errorf("text = %+v", text)
	}
}

func TestExtractTextEndsAtItsWallLimit(t *testing.T) {
	t.Parallel()
	p := toolTextProcessor(t)
	opts := TextOptions{Limits: TextLimits{WallTime: 1}}
	if _, _, err := extractBytes(t, p, typeHTML, []byte("<p>x</p>"), opts); !errors.Is(err, ErrTimeLimit) {
		t.Errorf("err = %v, want ErrTimeLimit", err)
	}
}

func TestExtractTextOfAClosedContext(t *testing.T) {
	t.Parallel()
	p := toolTextProcessor(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, err := p.ExtractText(ctx, writeFile(t, "content", []byte("<p>x</p>")), t.TempDir(), TextOptions{Type: typeHTML})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
}

// Each reader runs its program with the arguments in its golden file, which
// are the ones that program has always been given for that format.
func TestExtractTextArgv(t *testing.T) {
	pdf, err := os.ReadFile("testdata/pdf/base14-two-pages.pdf")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name, typ string
		data      func() []byte
	}{
		{"text-pdftotext", typePDF, func() []byte { return pdf }},
		{"text-pandoc-docx", typeDOCX, func() []byte { return fixture(t, "sample.docx") }},
		{"text-pandoc-odt", typeODT, func() []byte { return fixture(t, "sample.odt") }},
		{"text-pandoc-epub", typeEPUB, func() []byte { return fixture(t, "sample.epub") }},
		{"text-pandoc-rtf", typeRTF, func() []byte { return fixture(t, "sample.rtf") }},
		{"text-pandoc-ipynb", typeIPYNB, func() []byte { return fixture(t, "sample.ipynb") }},
		{"text-pandoc-latex", "text/x-tex", func() []byte { return fixture(t, "sample.tex") }},
		{"text-pandoc-docbook", "application/docbook+xml", func() []byte { return fixture(t, "sample.docbook") }},
		{"text-pandoc-fb2", "application/x-fictionbook+xml", func() []byte { return fixture(t, "sample.fb2") }},
		{"text-lynx", typeHTML, func() []byte { return []byte("<html><body><p>porcupine sentinel</p></body></html>") }},
		{"text-catdoc", typeDOC, func() []byte { return fixture(t, "word97.doc") }},
		{"text-catppt", typePPT, func() []byte { return fixture(t, "powerpoint97.ppt") }},
		{"text-xls2csv", typeXLS, func() []byte { return fixture(t, "sheet97.xls") }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p, rec, g := goldenProcessor(t, c.name, Config{TextTypes: TextTypes()})
			g.out = t.TempDir()
			path := writeFile(t, "content", c.data())
			if _, _, err := p.ExtractText(context.Background(), path, g.out, TextOptions{Type: c.typ}); err != nil {
				t.Fatal(err)
			}
			checkGolden(t, c.name, goldenArgv(rec.calls, g.out))
		})
	}
}

// oleHeader returns a compound file's header with the sector size, first
// directory sector and FAT sectors given.
func oleHeader(shift uint16, firstDir uint32, fatSectors []uint32) []byte {
	hdr := make([]byte, 1<<shift)
	copy(hdr, oleSignature)
	binary.LittleEndian.PutUint16(hdr[oleSectorShift:], shift)
	binary.LittleEndian.PutUint32(hdr[0x2c:], uint32(len(fatSectors)))
	binary.LittleEndian.PutUint32(hdr[oleFirstDir:], firstDir)
	binary.LittleEndian.PutUint32(hdr[oleFirstDifat:], oleEndOfChain)
	for i := range oleDifatEntries {
		v := uint32(0xffffffff)
		if i < len(fatSectors) {
			v = fatSectors[i]
		}
		binary.LittleEndian.PutUint32(hdr[oleDifatInHdr+4*i:], v)
	}
	return hdr
}

// oleEntry returns a directory entry for a stream named name.
func oleEntry(name string) []byte {
	e := make([]byte, oleDirEntryLen)
	units := utf16.Encode([]rune(name))
	for i, u := range units {
		binary.LittleEndian.PutUint16(e[2*i:], u)
	}
	binary.LittleEndian.PutUint16(e[64:], uint16(2*len(units)+2))
	e[66] = oleStreamType
	return e
}

func gateOf(t *testing.T, data []byte, streams ...string) error {
	t.Helper()
	f, err := os.Open(writeFile(t, "ole", data))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	return gateOLE(streams...)(f, int64(len(data)))
}

func TestOLEGateFindsAStreamOfEitherSectorSize(t *testing.T) {
	t.Parallel()
	for _, shift := range []uint16{9, 12} {
		secSize := 1 << shift
		hdr := oleHeader(shift, 0, []uint32{1})
		dir := make([]byte, secSize)
		copy(dir, oleEntry("Other"))
		copy(dir[oleDirEntryLen:], oleEntry("Workbook"))
		fat := make([]byte, secSize)
		binary.LittleEndian.PutUint32(fat, oleEndOfChain)
		binary.LittleEndian.PutUint32(fat[4:], 0xfffffffd)
		file := slices.Concat(hdr, dir, fat)
		if err := gateOf(t, file, "Workbook", "Book"); err != nil {
			t.Errorf("sector size %d: %v", secSize, err)
		}
		if err := gateOf(t, file, "WordDocument"); !errors.Is(err, ErrUnsupportedType) {
			t.Errorf("sector size %d, another stream: err = %v, want ErrUnsupportedType", secSize, err)
		}
	}
}

// A directory whose chain returns to a sector it has read is decided at once.
func TestOLEGateStopsAtACycleInTheDirectoryChain(t *testing.T) {
	t.Parallel()
	hdr := oleHeader(9, 0, []uint32{2})
	dir := make([]byte, 512)
	fat := make([]byte, 512)
	binary.LittleEndian.PutUint32(fat, 1) // sector 0 goes to sector 1
	binary.LittleEndian.PutUint32(fat[4:], 0)
	file := slices.Concat(hdr, dir, dir, fat)
	if err := gateOf(t, file, "WordDocument"); !errors.Is(err, ErrUnsupportedType) || !strings.Contains(err.Error(), "returns to a sector") {
		t.Errorf("err = %v, want a refusal for the cycle", err)
	}
}

// A directory of about a million entries is read no further than maxOLEEntries
// of them, with an allocation that does not grow with the file.
func TestOLEGateBoundsAMillionEntryDirectory(t *testing.T) {
	// Not parallel: the allocation is read from the whole process.
	const sectors = 1_000_000 / 32 // 32 entries to a 4096-byte sector
	const secSize = 4096
	fatSectors := (sectors + 1023) / 1024
	fatIDs := make([]uint32, fatSectors)
	for i := range fatIDs {
		fatIDs[i] = uint32(sectors + i)
	}
	f, err := os.Create(filepath.Join(t.TempDir(), "big.doc"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	size := int64(1+sectors+fatSectors) * secSize
	if err := f.Truncate(size); err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt(oleHeader(12, 0, fatIDs), 0); err != nil {
		t.Fatal(err)
	}
	fat := make([]byte, fatSectors*secSize)
	for i := range sectors {
		binary.LittleEndian.PutUint32(fat[4*i:], uint32(i+1))
	}
	binary.LittleEndian.PutUint32(fat[4*(sectors-1):], oleEndOfChain)
	for i := range fatSectors {
		binary.LittleEndian.PutUint32(fat[4*(sectors+i):], 0xfffffffd)
	}
	if _, err := f.WriteAt(fat, int64(1+sectors)*secSize); err != nil {
		t.Fatal(err)
	}
	// The stream the gate wants is the last of a million entries.
	if _, err := f.WriteAt(oleEntry("WordDocument"), int64(sectors)*secSize+secSize-oleDirEntryLen); err != nil {
		t.Fatal(err)
	}
	gate := gateOLE("WordDocument")
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	err = gate(f, size)
	runtime.ReadMemStats(&after)
	if !errors.Is(err, ErrUnsupportedType) {
		t.Errorf("err = %v, want ErrUnsupportedType", err)
	}
	if used := after.TotalAlloc - before.TotalAlloc; used > 1<<20 {
		t.Errorf("the gate allocated %d bytes for a %d-byte file", used, size)
	}
}

// A compound file whose directory cannot be read is not thereby of another
// type: the operating system's error is the host's, and a retry may succeed.
func TestOLEGateReadFailureIsNotATypeRefusal(t *testing.T) {
	t.Parallel()
	doc := fixture(t, "word97.doc")
	err := gateOLE("WordDocument")(failingReaderAt{bytes.NewReader(doc), oleHeaderLen + 1, syscall.EIO}, int64(len(doc)))
	if errors.Is(err, ErrUnsupportedType) || !errors.Is(err, syscall.EIO) {
		t.Errorf("err = %v, want the I/O error and not ErrUnsupportedType", err)
	}
}

// A call cancelled during the type check is cancelled, not a refusal of the
// type.
func TestOLEGateCancellationIsTheContextsError(t *testing.T) {
	t.Parallel()
	doc := fixture(t, "word97.doc")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	in := &ctxReaderAt{ctx: ctx, r: bytes.NewReader(doc)}
	if err := gateOLE("WordDocument")(in, int64(len(doc))); !errors.Is(err, context.Canceled) || errors.Is(err, ErrUnsupportedType) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
	if err := gatePDF(in, int64(len(doc))); !errors.Is(err, context.Canceled) {
		t.Errorf("PDF gate: err = %v, want context.Canceled", err)
	}
}
