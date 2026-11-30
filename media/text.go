package media

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"time"
	"unicode/utf8"
)

// The fixed limits of text extraction.
const (
	// maxTextInputBytes is the largest file a reader is given, whatever
	// Caps.MaxInputBytes says: a reader parses the whole input before it
	// emits any text, so the output's cap does not bound what it allocates.
	maxTextInputBytes = 256 << 20
	// maxTextBytes is the ceiling of TextOptions.MaxBytes, which a zero value
	// stands for.
	maxTextBytes = 64 << 20
	// textSlack is how many bytes past the cap a reader that reads raw bytes
	// takes, so that the cut can find a whole rune to end on.
	textSlack = utf8.UTFMax
)

// Media types the text readers read, besides the document types in render.go.
const (
	typeTextPlain = "text/plain"
	typeXLSX      = "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
	typePPTX      = "application/vnd.openxmlformats-officedocument.presentationml.presentation"
	typeODS       = "application/vnd.oasis.opendocument.spreadsheet"
	typeODP       = "application/vnd.oasis.opendocument.presentation"
	typeEML       = "message/rfc822"
)

// textReader reads one media type as text.
type textReader struct {
	// name is Text.Reader.
	name string
	// gate checks that the bytes of the input are of the type; nil reads the
	// input as named, for a type its bytes cannot name.
	gate func(in io.ReaderAt, size int64) error
	// tool is the program of a reader that runs one, with args giving its
	// arguments for the input ref and a heap ceiling for runtimes that take
	// one; both are empty for a reader that parses in this process.
	tool string
	args func(ref, heap string) []string
	// parse reads the input in this process, writing text to w; it is nil for
	// a reader that runs a program.
	parse func(ctx context.Context, in io.ReaderAt, size int64, w io.Writer, o parseOptions) error
}

// parseOptions are what an in-process reader takes from the call.
type parseOptions struct {
	// maxText is the cap on the text, which bounds what a part of a message
	// is read to.
	maxText int64
}

// textReaders maps each media type TextTypes lists to its reader.
var textReaders = map[string]textReader{
	typeXLSX: {name: "ooxml:xlsx", gate: gateOOXML(`spreadsheetml\.(sheet|template)(\.macroEnabled)?\.main\+xml`), parse: parseXLSX},
	typePPTX: {name: "ooxml:pptx", gate: gateOOXML(`presentationml\.(presentation|template|slideshow)(\.macroEnabled)?\.main\+xml`), parse: parsePPTX},
	typeODS:  {name: "odf:ods", gate: gateODF(typeODS), parse: parseODF},
	typeODP:  {name: "odf:odp", gate: gateODF(typeODP), parse: parseODF},
	typeEML:  {name: "eml", parse: parseEML},
}

func init() {
	for _, typ := range directTextTypes {
		textReaders[typ] = textReader{name: "direct", parse: parseDirect}
	}
}

// directTextTypes are the types that are plain text, read as they are.
var directTextTypes = []string{
	typeTextPlain,
	"application/ecmascript",
	"application/graphql",
	"application/javascript",
	"application/json",
	"application/ld+json",
	"application/sql",
	"application/toml",
	"application/x-javascript",
	"application/x-sh",
	"application/x-shellscript",
	"application/x-yaml",
	"application/xml",
	"application/yaml",
}

// TextTypes returns the media types a Processor can read as text when
// Config.TextTypes names them, sorted. Later versions may add types.
//
// A type whose bytes identify it (PDF, the zip packages, the compound-file
// formats, RTF) is checked against them. The others are text, or text in a
// markup, and are read as named, so a caller that names one for a file of
// another kind gets that kind's bytes as text, with invalid UTF-8 replaced. A
// type that none lists, such as text/csv, is for the caller to name as
// text/plain.
func TextTypes() []string {
	out := make([]string, 0, len(textReaders))
	for typ := range textReaders {
		out = append(out, typ)
	}
	slices.Sort(out)
	return out
}

// resolveTextTypes returns the set requested as a sorted list without
// repeats; it is an error to name a type TextTypes lacks. Nil and empty both
// read nothing.
func resolveTextTypes(requested []string) ([]string, error) {
	out := slices.Clone(requested)
	slices.Sort(out)
	out = slices.Compact(out)
	for _, typ := range out {
		if _, ok := textReaders[typ]; !ok {
			return nil, fmt.Errorf("text types: %q is not a type TextTypes lists", typ)
		}
	}
	return out, nil
}

// TextOptions say how ExtractText reads a file.
type TextOptions struct {
	// Type is the media type to read the file as, one of Config.TextTypes.
	// It is required: no file's name or leading bytes are used to choose it.
	Type string
	// MaxBytes is the most bytes of text written, at least 1 and at most 64
	// MiB; the text is cut there on a rune boundary. Zero means 64 MiB.
	MaxBytes int64
	// Limits bound the reader's run.
	Limits TextLimits
}

// TextLimits bound the reading of one ExtractText call. A negative field is
// refused with ErrInvalidRequest. A zero field is the bound every tool run of
// the Processor has, from its Resources: CPUTime is Resources.CPUTime,
// AddressSpace the limit of any run, and WallTime Resources.TimeLimit.
//
// CPUTime and AddressSpace are enforced by the sandbox on a reader that runs
// a program, so have no effect with Config.Unsandboxed; a reader that runs in
// this process is bounded by WallTime and by the fixed limits of its type.
type TextLimits struct {
	// CPUTime is the CPU time the run may use, summed over its threads. It
	// must be a whole number of seconds. Zero means Resources.CPUTime. Over it
	// the call fails with ErrTimeLimit.
	CPUTime time.Duration
	// WallTime is the wall-clock time the call may take. Zero means
	// Resources.TimeLimit. Over it the call fails with ErrTimeLimit.
	WallTime time.Duration
	// AddressSpace is the address space the run may map, in bytes. Zero means
	// the limit of any run: Resources.Memory plus Resources.Map plus 5 GiB. A
	// nonzero value must be at least 2 GiB, which the sandbox helper needs. A
	// reader whose runtime takes a heap ceiling is given an eighth of it.
	AddressSpace int64
}

// Text describes the file ExtractText wrote.
type Text struct {
	// Name is the file's name in the call's directory: 000.txt.
	Name string
	// Bytes is the file's size, which is zero for a file with no text.
	Bytes int64
	// Chars is the number of runes in the file.
	Chars int64
	// Truncated is set when the text was cut at TextOptions.MaxBytes.
	Truncated bool
	// Reader names the program or parser that read the file: "pdftotext",
	// "pandoc:docx", "lynx", "catdoc", "catppt", "xls2csv", "ooxml:xlsx",
	// "ooxml:pptx", "odf:ods", "odf:odp", "eml", "direct" and the like. A new
	// reader gets a new name; an existing one's name does not change.
	Reader string
}

// textLimits are TextLimits resolved against a Processor.
type textLimits struct {
	rlimits rlimits
	wall    time.Duration
}

func (l TextLimits) resolve(res Resources) (textLimits, error) {
	for _, f := range []struct {
		name string
		v    int64
	}{{"CPUTime", int64(l.CPUTime)}, {"WallTime", int64(l.WallTime)}, {"AddressSpace", l.AddressSpace}} {
		if f.v < 0 {
			return textLimits{}, invalid("Limits.%s is negative: %d", f.name, f.v)
		}
	}
	if l.CPUTime != 0 && l.CPUTime%time.Second != 0 {
		return textLimits{}, invalid("Limits.CPUTime %v is not a whole number of seconds", l.CPUTime)
	}
	if l.AddressSpace != 0 && l.AddressSpace < minAddressSpace {
		return textLimits{}, invalid("Limits.AddressSpace %d is below %d, which the sandbox helper needs", l.AddressSpace, int64(minAddressSpace))
	}
	out := textLimits{rlimits: rlimitsFor(res), wall: res.TimeLimit}
	if l.CPUTime != 0 {
		out.rlimits.CPU = uint64(l.CPUTime / time.Second)
	}
	if l.WallTime != 0 {
		out.wall = l.WallTime
	}
	if l.AddressSpace != 0 {
		out.rlimits.Address = uint64(l.AddressSpace)
	}
	return out, nil
}

// ExtractText reads the file at path, which may be relative, as the text of
// opts.Type and writes the text into dir, which must exist and be empty, as
// 000.txt, valid UTF-8 and at most opts.MaxBytes long. Invalid UTF-8 from the
// reader is replaced, a run of bad bytes by one U+FFFD, and the text is cut on
// a rune boundary at the cap, with Text.Truncated set. A file with no text
// gives an empty 000.txt, not an error.
//
// opts.Type must be one of Config.TextTypes (else ErrUnsupportedType), and the
// file's bytes must be of that type where TextTypes says they are checked
// (else ErrUnsupportedType): a PDF has its header, a zip package its mimetype
// entry or content types, a compound file the stream of its application, an
// RTF file its opening group. The file
// must be a regular file of at most Caps.MaxInputBytes and 256 MiB (else
// ErrTooLarge). It is opened once and read only through that descriptor; it
// is refused with ErrInputChanged if it changes during the call.
//
// A reader of a zip
// container refuses one of more than 10,000 entries, or whose entries
// decompress to more than 256 MiB in all, with ErrTooLarge. A reader that
// runs a program runs it in the sandbox, with no network, the limits of
// opts.Limits and no heap beyond 1 GiB where its runtime takes a ceiling, and
// where Processor.Confinement says render runs are confined, confined to the
// input and a directory of its own. The program's output is cut as it
// arrives, and the program is stopped once the text is full.
//
// The Usage covers the tool runs of the call, also when it fails. Errors wrap
// ErrInvalidRequest, ErrUnsupportedType, ErrMalformed (a file of the type's
// bytes that cannot be read as it, such as ill-formed XML or a message with a
// malformed header), ErrTooLarge, ErrTimeLimit, ErrInputChanged, ErrClosed or
// ctx's error, or are a *ToolError. A call that
// fails leaves dir as it found it.
func (p *Processor) ExtractText(ctx context.Context, path, dir string, opts TextOptions) (Text, Usage, error) {
	if !p.beginOpen() {
		return Text{}, Usage{}, fmt.Errorf("extract text: processor: %w", ErrClosed)
	}
	defer p.opening.Done()
	var m meter
	text, err := p.extractText(ctx, &m, path, dir, opts)
	if err != nil {
		return Text{}, m.usage, fmt.Errorf("extract text: %w", err)
	}
	return text, m.usage, nil
}

func (p *Processor) extractText(ctx context.Context, m *meter, path, dir string, opts TextOptions) (Text, error) {
	reader, ok := textReaders[opts.Type]
	if !ok || !p.texts[opts.Type] {
		return Text{}, unrecognized(opts.Type + " is not among Config.TextTypes")
	}
	maxBytes := opts.MaxBytes
	switch {
	case maxBytes == 0:
		maxBytes = maxTextBytes
	case maxBytes < 0 || maxBytes > maxTextBytes:
		return Text{}, invalid("MaxBytes %d is not in 1 to %d", opts.MaxBytes, int64(maxTextBytes))
	}
	limits, err := opts.Limits.resolve(p.res)
	if err != nil {
		return Text{}, err
	}
	if dir, err = filepath.Abs(dir); err != nil {
		return Text{}, err
	}
	if err := requireEmptyDir(dir); err != nil {
		return Text{}, err
	}
	f, abs, info, err := p.openRegular(path)
	if err != nil {
		return Text{}, err
	}
	defer func() { _ = f.Close() }()
	id, size := idOf(info), info.Size()
	if size > maxTextInputBytes {
		return Text{}, tooLarge("file is %d bytes, the limit for text is %d", size, int64(maxTextInputBytes))
	}
	runCtx, cancel := context.WithTimeout(ctx, limits.wall)
	defer cancel()
	in := &ctxReaderAt{ctx: runCtx, r: f}
	if reader.gate != nil {
		if err := reader.gate(in, size); err != nil {
			if changed := inputChanged(f, id); errors.Is(changed, ErrInputChanged) && runCtx.Err() == nil {
				return Text{}, changed
			}
			return Text{}, textError(ctx, runCtx, err, limits)
		}
	}
	name := numbered(0, ".txt")
	sink, err := newTextSink(filepath.Join(dir, name), maxBytes, cancel)
	if err != nil {
		return Text{}, err
	}
	if p.beforeRead != nil {
		p.beforeRead()
	}
	if reader.tool != "" {
		err = p.runTextTool(runCtx, m, reader, f, abs, id, limits, sink)
	} else {
		err = reader.parse(runCtx, in, size, sink, parseOptions{maxText: maxBytes})
	}
	if err != nil && !sink.full {
		_ = sink.discard()
		clearDir(dir)
		// A file that changed while it was read is why it did not read.
		if changed := inputChanged(f, id); errors.Is(changed, ErrInputChanged) && runCtx.Err() == nil {
			return Text{}, changed
		}
		return Text{}, textError(ctx, runCtx, err, limits)
	}
	text, err := sink.finish()
	if err != nil {
		clearDir(dir)
		return Text{}, err
	}
	if changed := inputChanged(f, id); changed != nil {
		clearDir(dir)
		return Text{}, changed
	}
	text.Name, text.Reader = name, reader.name
	return text, nil
}

// inputChanged returns an error wrapping ErrInputChanged when the file f
// holds is no longer the one with identity id, and the error of its Stat when
// that fails; nil when it is unchanged.
func inputChanged(f *os.File, id fileID) error {
	cur, err := f.Stat()
	if err != nil {
		return fmt.Errorf("source: %w", withoutPath(err))
	}
	if idOf(cur) != id || unlinked(cur) {
		return fmt.Errorf("source: %w during the call", ErrInputChanged)
	}
	return nil
}

// textError attributes the failure err of a call whose own context was runCtx,
// derived from the caller's ctx: the call's wall limit is ErrTimeLimit.
func textError(ctx, runCtx context.Context, err error, limits textLimits) error {
	if ctx.Err() == nil && errors.Is(runCtx.Err(), context.DeadlineExceeded) && !errors.Is(err, ErrTimeLimit) {
		return fmt.Errorf("%w: the call reached its wall time limit of %v", ErrTimeLimit, limits.wall)
	}
	return err
}

// errTextFull is what a textSink returns once the text has reached its cap, to
// stop a reader that has no more to give.
var errTextFull = errors.New("the text is at its limit")

// textSink receives a reader's bytes and writes them as valid UTF-8 to a
// file, at most max bytes of it. It replaces each run of invalid bytes with
// one U+FFFD, as bytes.ToValidUTF8 does, across the writes it is given.
type textSink struct {
	file *os.File
	w    *bufio.Writer
	max  int64
	// stop ends the reader's run once the text is full.
	stop func()

	written, chars int64
	// carry holds the first bytes of a rune that a write cut short.
	carry     []byte
	inInvalid bool
	full      bool
	truncated bool
}

func newTextSink(path string, max int64, stop func()) (*textSink, error) {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return nil, err
	}
	return &textSink{file: file, w: bufio.NewWriterSize(file, 64<<10), max: max, stop: stop}, nil
}

// Write takes b as the reader's next bytes. It returns errTextFull, and
// writes no more, once a rune would not fit under the cap.
func (s *textSink) Write(b []byte) (int, error) {
	n := len(b)
	if s.full {
		return 0, errTextFull
	}
	if len(s.carry) > 0 {
		b = append(s.carry, b...)
		s.carry = nil
	}
	for len(b) > 0 {
		if !utf8.FullRune(b) {
			s.carry = append([]byte(nil), b...)
			return n, nil
		}
		r, size := utf8.DecodeRune(b)
		if r == utf8.RuneError && size == 1 {
			if !s.inInvalid {
				if err := s.emit([]byte(string(utf8.RuneError))); err != nil {
					return 0, err
				}
				s.inInvalid = true
			}
		} else {
			if err := s.emit(b[:size]); err != nil {
				return 0, err
			}
			s.inInvalid = false
		}
		b = b[size:]
	}
	return n, nil
}

// emit writes one rune, or marks the text full when it does not fit.
func (s *textSink) emit(r []byte) error {
	if s.written+int64(len(r)) > s.max {
		s.full, s.truncated = true, true
		s.stop()
		return errTextFull
	}
	if _, err := s.w.Write(r); err != nil {
		return err
	}
	s.written += int64(len(r))
	s.chars++
	return nil
}

// finish ends the text, replacing the bytes of a rune the reader never
// finished, and closes the file.
func (s *textSink) finish() (Text, error) {
	if !s.full && len(s.carry) > 0 && !s.inInvalid {
		_ = s.emit([]byte(string(utf8.RuneError)))
	}
	err := s.w.Flush()
	if cerr := s.file.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return Text{}, err
	}
	return Text{Bytes: s.written, Chars: s.chars, Truncated: s.truncated}, nil
}

// discard closes the file of a failed call.
func (s *textSink) discard() error { return s.file.Close() }

// ctxReaderAt reads r until ctx ends, so that a reader in this process stops
// at the call's wall limit.
type ctxReaderAt struct {
	ctx context.Context
	r   io.ReaderAt
}

func (c *ctxReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.ReadAt(p, off)
}

// sectionOf returns a reader of the first size bytes of in.
func sectionOf(in io.ReaderAt, size int64) *io.SectionReader { return io.NewSectionReader(in, 0, size) }
