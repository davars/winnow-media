package media

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// The fixed limits of reading a zip container.
const (
	// maxZipEntries is the most entries a container's central directory may
	// list. A zip of many tiny parts costs a reader much without any one
	// large entry, which maxZipBytes alone does not stop; the packages the
	// readers take have tens to low hundreds of parts.
	maxZipEntries = 10_000
	// maxZipBytes is the most bytes all of a container's entries may
	// decompress to together. It is metered as the entries are read, since
	// the sizes a container declares are its own claims.
	maxZipBytes = maxTextInputBytes
	// maxContentTypesBytes is how much of a package's content types or
	// mimetype entry the type check reads.
	maxContentTypesBytes = 1 << 20
)

// zipBudget meters the bytes decompressed from one container, across every
// entry opened under it.
type zipBudget struct {
	ctx       context.Context
	remaining int64
}

// openZip reads the central directory of the zip container in holds, within
// the entry limit, and returns it with a budget of maxZipBytes. The entry
// count and the directory's size are taken from the end-of-central-directory
// record, which a reader reads before it takes anything else, so that a
// directory claiming millions of entries is refused without being read.
func openZip(ctx context.Context, in io.ReaderAt, size int64) (*zip.Reader, *zipBudget, error) {
	in = faultsOf(in)
	if err := checkZipDirectory(in, size); err != nil {
		return nil, nil, err
	}
	// The directory's declared size and count are the file's own claims, and
	// archive/zip counts the records it finds against the count only modulo
	// 65536, so what it reads is bounded here instead.
	lim := &dirLimit{r: in, left: maxZipDirBytes + zipTailReads}
	zr, err := zip.NewReader(lim, size)
	lim.done = true
	if err != nil {
		var re *readError
		switch {
		case errors.Is(err, ErrTooLarge) || errors.As(err, &re):
			return nil, nil, err
		case ctx.Err() != nil:
			return nil, nil, ctx.Err()
		}
		return nil, nil, unrecognized("not a zip archive")
	}
	if len(zr.File) > maxZipEntries {
		return nil, nil, tooLarge("zip has %d entries, the limit is %d", len(zr.File), maxZipEntries)
	}
	return zr, &zipBudget{ctx: ctx, remaining: maxZipBytes}, nil
}

// dirLimit fails the reads that take more than left bytes in all, with
// ErrTooLarge, until done is set: the reads of a zip's directory, which a
// file can make as long as it likes, and not those of its entries, which the
// budget meters.
type dirLimit struct {
	r    io.ReaderAt
	left int64
	done bool
}

func (l *dirLimit) ReadAt(p []byte, off int64) (int, error) {
	if !l.done {
		if l.left -= int64(len(p)); l.left < 0 {
			return 0, tooLarge("zip's central directory is over %d bytes", int64(maxZipDirBytes))
		}
	}
	return l.r.ReadAt(p, off)
}

// The signatures and offsets of the zip records checkZipDirectory reads.
const (
	zipEOCDSig      = 0x06054b50
	zipDirHeaderSig = 0x02014b50
	zipEOCDLen      = 22
	zipMaxComment   = 1<<16 - 1
	zip64LocatorSig = 0x07064b50
	zip64LocatorLen = 20
	zip64EOCDSig    = 0x06064b50
	zip64EOCDMinLen = 56
	maxZipDirBytes  = maxZipEntries * 1024
	zipMaxRecord    = 46 + 3*zipMaxComment
	// zipTailReads is what archive/zip reads of the end of a file before the
	// directory: its end record and the comment's room.
	zipTailReads     = 4 * zipMaxComment
	zipEOCDEntries   = 10
	zipEOCDDirBytes  = 12
	zipEOCDDirStart  = 16
	zip64EOCDEntries = 32
	zip64EOCDBytes   = 40
	zip64EOCDStart   = 48
)

// checkZipDirectory refuses a zip whose end-of-central-directory record, or
// its zip64 form, declares more than maxZipEntries entries or a central
// directory of more than maxZipDirBytes, and a file with no such record. It
// reads at most 64 KiB and the zip64 record, and allocates no more.
func checkZipDirectory(in io.ReaderAt, size int64) error {
	in = faultsOf(in)
	n := min(size, zipEOCDLen+zipMaxComment)
	tail := make([]byte, n)
	if _, err := in.ReadAt(tail, size-n); err != nil && err != io.EOF {
		return malformed(err)
	}
	at := -1
	for i := len(tail) - zipEOCDLen; i >= 0; i-- {
		if binary.LittleEndian.Uint32(tail[i:]) == zipEOCDSig {
			at = i
			break
		}
	}
	if at < 0 {
		return unrecognized("not a zip archive")
	}
	eocd := tail[at:]
	end := size - n + int64(at) // where the end record is
	dirStart := int64(binary.LittleEndian.Uint32(eocd[zipEOCDDirStart:]))
	entries := uint64(binary.LittleEndian.Uint16(eocd[zipEOCDEntries:]))
	dirBytes := uint64(binary.LittleEndian.Uint32(eocd[zipEOCDDirBytes:]))
	if entries == 0xffff || dirBytes == 0xffffffff {
		// The zip64 record is found by its locator, just before this one.
		if loc := int64(at) - zip64LocatorLen; loc >= 0 && binary.LittleEndian.Uint32(tail[loc:]) == zip64LocatorSig {
			off := binary.LittleEndian.Uint64(tail[loc+8:])
			rec := make([]byte, zip64EOCDMinLen)
			if off <= uint64(size) && int64(off)+zip64EOCDMinLen <= size {
				_, err := in.ReadAt(rec, int64(off))
				if err == nil && binary.LittleEndian.Uint32(rec) == zip64EOCDSig {
					entries = binary.LittleEndian.Uint64(rec[zip64EOCDEntries:])
					dirBytes = binary.LittleEndian.Uint64(rec[zip64EOCDBytes:])
					end, dirStart = int64(off), int64(binary.LittleEndian.Uint64(rec[zip64EOCDStart:]))
				} else if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
					return err
				}
			}
		}
	}
	if entries > maxZipEntries {
		return tooLarge("zip declares %d entries, the limit is %d", entries, maxZipEntries)
	}
	if dirBytes > maxZipDirBytes {
		return tooLarge("zip's central directory is %d bytes, the limit is %d", dirBytes, maxZipDirBytes)
	}
	// Where the directory starts and ends says how much the reader will read,
	// whatever the record declares: it must fit the entries declared. A zip
	// that follows other bytes has an offset that counts from its own start,
	// which archive/zip corrects for unless a directory header is found at the
	// offset as declared; so does this.
	if dirStart >= 0 && dirStart <= end && end-int64(dirBytes)-dirStart > 0 {
		var sig [4]byte
		if _, err := in.ReadAt(sig[:], dirStart); err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
			return err
		}
		if binary.LittleEndian.Uint32(sig[:]) != zipDirHeaderSig {
			dirStart = end - int64(dirBytes)
		}
	}
	if dirStart >= 0 && dirStart <= end {
		if span := uint64(end - dirStart); span > maxZipDirBytes || span > entries*zipMaxRecord {
			return tooLarge("zip's central directory is %d bytes, more than %d entries or %d bytes allow", span, entries, int64(maxZipDirBytes))
		}
	}
	return nil
}

// open decompresses one entry under the budget. Its reads fail once the
// budget is spent, with ErrTooLarge, rather than end short, so that a bomb
// is refused and not read as a smaller document.
func (b *zipBudget) open(f *zip.File) (io.ReadCloser, error) {
	rc, err := f.Open()
	if err != nil {
		return nil, malformed(err)
	}
	return &meteredEntry{rc: rc, budget: b}, nil
}

type meteredEntry struct {
	rc     io.ReadCloser
	budget *zipBudget
}

func (e *meteredEntry) Read(p []byte) (int, error) {
	if err := e.budget.ctx.Err(); err != nil {
		return 0, err
	}
	if e.budget.remaining <= 0 {
		return 0, tooLarge("zip entries decompress to more than %d bytes in all", int64(maxZipBytes))
	}
	if int64(len(p)) > e.budget.remaining {
		p = p[:e.budget.remaining]
	}
	n, err := e.rc.Read(p)
	e.budget.remaining -= int64(n)
	return n, err
}

func (e *meteredEntry) Close() error { return e.rc.Close() }

// findZipFile returns the entry with the exact name, or nil.
func findZipFile(files []*zip.File, name string) *zip.File {
	for _, f := range files {
		if f.Name == name {
			return f
		}
	}
	return nil
}

// zipFilesMatching returns the entries whose name has the prefix and suffix,
// sorted by name so that the same input gives the same text. That is not the
// order of a workbook's sheets or a deck's slides (sheet10.xml sorts before
// sheet2.xml): the text is a bag of strings, not a layout.
func zipFilesMatching(files []*zip.File, prefix, suffix string) []*zip.File {
	var out []*zip.File
	for _, f := range files {
		if strings.HasPrefix(f.Name, prefix) && strings.HasSuffix(f.Name, suffix) {
			out = append(out, f)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// readEntry returns the first limit bytes of the entry named name, or nil
// when the container has none.
func readEntry(zr *zip.Reader, b *zipBudget, name string, limit int64) ([]byte, error) {
	f := findZipFile(zr.File, name)
	if f == nil {
		return nil, nil
	}
	rc, err := b.open(f)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rc.Close() }()
	data, err := io.ReadAll(io.LimitReader(rc, limit))
	if err != nil {
		return nil, malformed(err)
	}
	return data, nil
}

// gateOOXML returns the check that an input is an Office Open XML package
// whose content types declare a main part matching pattern.
func gateOOXML(pattern string) func(io.ReaderAt, int64) error {
	re := regexp.MustCompile(pattern)
	return func(in io.ReaderAt, size int64) error {
		zr, b, err := openZip(context.Background(), in, size)
		if err != nil {
			return err
		}
		types, err := readEntry(zr, b, "[Content_Types].xml", maxContentTypesBytes)
		if err != nil {
			return err
		}
		if !re.Match(types) {
			return unrecognized("the package's content types do not declare the type")
		}
		return nil
	}
}

// gateODF returns the check that an input is an OpenDocument package whose
// mimetype entry is typ.
func gateODF(typ string) func(io.ReaderAt, int64) error {
	return func(in io.ReaderAt, size int64) error {
		zr, b, err := openZip(context.Background(), in, size)
		if err != nil {
			return err
		}
		mimetype, err := readEntry(zr, b, "mimetype", 256)
		if err != nil {
			return err
		}
		if string(bytes.TrimSpace(mimetype)) != typ {
			return unrecognized("the package's mimetype entry is not " + typ)
		}
		return nil
	}
}

// parseDirect writes the input as it is.
func parseDirect(ctx context.Context, in io.ReaderAt, size int64, w io.Writer, _ parseOptions) error {
	_, err := io.Copy(w, sectionOf(&ctxReaderAt{ctx: ctx, r: faultsOf(in)}, size))
	return err
}

// joiner writes strings separated by a newline.
type joiner struct {
	w     io.Writer
	wrote bool
}

func (j *joiner) add(s string) error {
	if j.wrote {
		if _, err := io.WriteString(j.w, "\n"); err != nil {
			return err
		}
	}
	j.wrote = true
	_, err := io.WriteString(j.w, s)
	return err
}

// xmlAttr returns the value of the unprefixed attribute named local, or "".
func xmlAttr(el xml.StartElement, local string) string {
	for _, a := range el.Attr {
		if a.Name.Local == local {
			return a.Value
		}
	}
	return ""
}

// parseXLSX writes the text of every cell of every worksheet: shared strings
// resolved by index, inline strings, and the literal <v> values, which cover
// numbers, booleans and the results of formulas.
func parseXLSX(ctx context.Context, in io.ReaderAt, size int64, w io.Writer, _ parseOptions) error {
	zr, budget, err := openZip(ctx, in, size)
	if err != nil {
		return err
	}
	var shared []string
	if f := findZipFile(zr.File, "xl/sharedStrings.xml"); f != nil {
		if shared, err = parseXLSXSharedStrings(budget, f); err != nil {
			return err
		}
	}
	out := &joiner{w: w}
	for _, f := range zipFilesMatching(zr.File, "xl/worksheets/sheet", ".xml") {
		if err := parseXLSXSheet(budget, f, shared, out); err != nil {
			return err
		}
	}
	return nil
}

// parseXLSXSharedStrings reads xl/sharedStrings.xml into a slice indexed as
// the workbook's own <si> order, which is how a cell refers to it. Every <si>,
// an empty one too, adds an entry so that the index stays aligned. The runs of
// a rich-text <si> are joined with no separator.
func parseXLSXSharedStrings(budget *zipBudget, f *zip.File) ([]string, error) {
	r, err := budget.open(f)
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close() }()

	dec := xml.NewDecoder(r)
	var out []string
	var inSI, inT bool
	var buf strings.Builder
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, malformed(fmt.Errorf("parsing sharedStrings.xml: %w", err))
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "si":
				inSI = true
				buf.Reset()
			case "t":
				if inSI {
					inT = true
				}
			}
		case xml.CharData:
			if inT {
				buf.Write(t)
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "t":
				inT = false
			case "si":
				inSI = false
				out = append(out, buf.String())
			}
		}
	}
	return out, nil
}

// parseXLSXSheet streams one worksheet, adding each cell's text in document
// order. A cell's type is <c t="...">: an index into the shared strings
// ("s"), an inline string ("inlineStr", text in <is><t>), or a literal <v>.
func parseXLSXSheet(budget *zipBudget, f *zip.File, shared []string, out *joiner) error {
	r, err := budget.open(f)
	if err != nil {
		return err
	}
	defer func() { _ = r.Close() }()

	dec := xml.NewDecoder(r)
	var inCell, inV, inIS, inT bool
	var cellType string
	var buf strings.Builder
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return malformed(fmt.Errorf("parsing %s: %w", f.Name, err))
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "c":
				inCell = true
				cellType = xmlAttr(t, "t")
			case "v":
				if inCell {
					inV = true
					buf.Reset()
				}
			case "is":
				if inCell {
					inIS = true
				}
			case "t":
				if inIS {
					inT = true
					buf.Reset()
				}
			}
		case xml.CharData:
			if inV || inT {
				buf.Write(t)
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "v":
				if inV {
					inV = false
					if cellType == "s" {
						if idx, err := strconv.Atoi(strings.TrimSpace(buf.String())); err == nil && idx >= 0 && idx < len(shared) {
							if s := shared[idx]; s != "" {
								if err := out.add(s); err != nil {
									return err
								}
							}
						}
					} else if s := strings.TrimSpace(buf.String()); s != "" {
						if err := out.add(s); err != nil {
							return err
						}
					}
				}
			case "t":
				if inT {
					inT = false
					if s := buf.String(); s != "" {
						if err := out.add(s); err != nil {
							return err
						}
					}
				}
			case "is":
				inIS = false
			case "c":
				inCell = false
				cellType = ""
			}
		}
	}
}

// parsePPTX writes the text of every <a:t> run of every slide, then of every
// notes page. A deck's slides are often sparse bullets and the notes carry
// the prose.
func parsePPTX(ctx context.Context, in io.ReaderAt, size int64, w io.Writer, _ parseOptions) error {
	zr, budget, err := openZip(ctx, in, size)
	if err != nil {
		return err
	}
	out := &joiner{w: w}
	for _, part := range []struct{ prefix string }{{"ppt/slides/slide"}, {"ppt/notesSlides/notesSlide"}} {
		for _, f := range zipFilesMatching(zr.File, part.prefix, ".xml") {
			if err := parseDrawingMLText(budget, f, out); err != nil {
				return err
			}
		}
	}
	return nil
}

// parseDrawingMLText streams one slide or notes part, adding the character
// data of every <a:t> run in document order.
func parseDrawingMLText(budget *zipBudget, f *zip.File, out *joiner) error {
	r, err := budget.open(f)
	if err != nil {
		return err
	}
	defer func() { _ = r.Close() }()

	dec := xml.NewDecoder(r)
	var inT bool
	var buf strings.Builder
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return malformed(fmt.Errorf("parsing %s: %w", f.Name, err))
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if t.Name.Local == "t" {
				inT = true
				buf.Reset()
			}
		case xml.CharData:
			if inT {
				buf.Write(t)
			}
		case xml.EndElement:
			if t.Name.Local == "t" {
				inT = false
				if s := buf.String(); s != "" {
					if err := out.add(s); err != nil {
						return err
					}
				}
			}
		}
	}
}

// parseODF writes the text of every <text:p> paragraph of content.xml, for a
// spreadsheet and a presentation alike, which both put their text there. A
// <text:span> is formatting inside a paragraph and not a boundary.
func parseODF(ctx context.Context, in io.ReaderAt, size int64, w io.Writer, _ parseOptions) error {
	zr, budget, err := openZip(ctx, in, size)
	if err != nil {
		return err
	}
	f := findZipFile(zr.File, "content.xml")
	if f == nil {
		return malformed(errors.New("the OpenDocument package has no content.xml"))
	}
	r, err := budget.open(f)
	if err != nil {
		return err
	}
	defer func() { _ = r.Close() }()

	out := &joiner{w: w}
	dec := xml.NewDecoder(r)
	var inP bool
	var buf strings.Builder
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return malformed(fmt.Errorf("parsing content.xml: %w", err))
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if t.Name.Local == "p" {
				inP = true
				buf.Reset()
			}
		case xml.CharData:
			if inP {
				buf.Write(t)
			}
		case xml.EndElement:
			if t.Name.Local == "p" {
				inP = false
				if s := strings.TrimSpace(buf.String()); s != "" {
					if err := out.add(s); err != nil {
						return err
					}
				}
			}
		}
	}
}

// parseEML writes an RFC 822 message's Subject, From and To headers and the
// text/plain parts of its body. It needs no size guard of its own: the input
// is within maxTextInputBytes, and a message has no decompression step that
// could expand it.
func parseEML(ctx context.Context, in io.ReaderAt, size int64, w io.Writer, o parseOptions) error {
	msg, err := mail.ReadMessage(sectionOf(&ctxReaderAt{ctx: ctx, r: faultsOf(in)}, size))
	if err != nil {
		return malformed(fmt.Errorf("parsing message headers: %w", err))
	}
	out := &joiner{w: w}
	for _, h := range []string{"Subject", "From", "To"} {
		if v := msg.Header.Get(h); v != "" {
			if err := out.add(h + ": " + v); err != nil {
				return err
			}
		}
	}
	if err := parseEMLBody(msg.Header, msg.Body, out, o.maxText); err != nil {
		return malformed(fmt.Errorf("reading message body: %w", err))
	}
	return nil
}

// parseEMLBody adds the text/plain content under one message or part. A
// multipart/* body recurses through mime/multipart, taking every nested
// text/plain leaf and skipping all else: attachments, and the alternatives of
// another type, such as the text/html half of a multipart/alternative pair.
// mail.Header and a part's textproto.MIMEHeader share a representation, so
// the message and its parts are one call.
func parseEMLBody(header mail.Header, body io.Reader, out *joiner, maxText int64) error {
	mediaType, params, err := mime.ParseMediaType(header.Get("Content-Type"))
	if err != nil || mediaType == "" {
		// RFC 5322's default for an absent or unparsable Content-Type.
		mediaType = "text/plain"
	}
	if strings.HasPrefix(mediaType, "multipart/") {
		boundary := params["boundary"]
		if boundary == "" {
			return fmt.Errorf("%s part has no boundary", mediaType)
		}
		mr := multipart.NewReader(body, boundary)
		for {
			part, err := mr.NextPart()
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
			if err := parseEMLBody(mail.Header(part.Header), part, out, maxText); err != nil {
				return err
			}
		}
	}
	if mediaType != "text/plain" {
		return nil
	}
	// A part's Content-Transfer-Encoding reads "" here when mime/multipart
	// already decoded quoted-printable and hid the header, so a part is never
	// decoded twice; base64 it does not decode. The message's own body never
	// passes through mime/multipart, so both are decoded here.
	decoded := decodeTransferEncoding(header.Get("Content-Transfer-Encoding"), body)
	data, err := io.ReadAll(io.LimitReader(decoded, maxText+textSlack))
	if err != nil {
		return err
	}
	return out.add(string(data))
}

func decodeTransferEncoding(cte string, r io.Reader) io.Reader {
	switch strings.ToLower(strings.TrimSpace(cte)) {
	case "base64":
		return base64.NewDecoder(base64.StdEncoding, r)
	case "quoted-printable":
		return quotedprintable.NewReader(r)
	default:
		return r
	}
}
