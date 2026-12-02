package media

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"unicode/utf16"
)

// Media types read by programs, besides those of render.go and text.go.
const (
	typeDOCX  = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	typeODT   = "application/vnd.oasis.opendocument.text"
	typeEPUB  = "application/epub+zip"
	typeRTF   = "application/rtf"
	typeDOC   = "application/msword"
	typePPT   = "application/vnd.ms-powerpoint"
	typeXLS   = "application/vnd.ms-excel"
	typeHTML  = "text/html"
	typeXHTML = "application/xhtml+xml"
	typeIPYNB = "application/x-ipynb+json"
)

// maxOLEEntries is how many directory entries of a compound file the type
// check reads looking for the stream that names the application; a file whose
// stream comes later is not of the type.
const maxOLEEntries = 4096

// The limits a tool reader runs under that its type does not set.
const (
	// textHeapDivisor is how many times a text run's address space must hold
	// the heap ceiling given to a reader whose runtime takes one: the
	// runtime's collector copies, and maps its own tables beside the heap.
	textHeapDivisor = 8
)

func init() {
	for typ, r := range map[string]textReader{
		typePDF:                         {name: "pdftotext", tool: "pdftotext", gate: gatePDF, args: func(ref, _ string) []string { return []string{ref, "-"} }},
		typeDOCX:                        pandocReader("docx", gateOOXML(`wordprocessingml\.(document|template)(\.macroEnabled)?\.main\+xml`)),
		typeODT:                         pandocReader("odt", gateODF(typeODT)),
		typeEPUB:                        pandocReader("epub", gateODF(typeEPUB)),
		typeRTF:                         pandocReader("rtf", gateRTF),
		"text/rtf":                      pandocReader("rtf", gateRTF),
		typeIPYNB:                       pandocReader("ipynb", nil),
		"text/x-tex":                    pandocReader("latex", nil),
		"application/x-latex":           pandocReader("latex", nil),
		"application/docbook+xml":       pandocReader("docbook", nil),
		"application/x-fictionbook+xml": pandocReader("fb2", nil),
		typeHTML:                        lynxReader(),
		typeXHTML:                       lynxReader(),
		typeDOC:                         {name: "catdoc", tool: "catdoc", gate: gateOLE("WordDocument"), args: func(ref, _ string) []string { return []string{"-d", "utf-8", ref} }},
		typePPT:                         {name: "catppt", tool: "catppt", gate: gateOLE("PowerPoint Document"), args: func(ref, _ string) []string { return []string{"-d", "utf-8", ref} }},
		typeXLS:                         {name: "xls2csv", tool: "xls2csv", gate: gateOLE("Workbook", "Book"), args: func(ref, _ string) []string { return []string{"-d", "utf-8", ref} }},
	} {
		textReaders[typ] = r
	}
}

// pandocReader reads one of pandoc's input formats to plain text.
//
// -f is required: the input has no extension to choose a reader by, and
// without it pandoc falls back to the markdown reader and latin1, emits the
// bytes as text and exits 0; the markdown reader's math parser can also
// backtrack on binary noise until the heap is gone. --wrap=none keeps the
// plain writer from breaking sentences at 72 columns. The heap ceiling makes
// a runaway input end with the runtime's own error rather than the host's
// OOM killer.
func pandocReader(format string, gate func(io.ReaderAt, int64) error) textReader {
	return textReader{name: "pandoc:" + format, tool: "pandoc", gate: gate, args: func(ref, heap string) []string {
		return []string{"+RTS", "-M" + heap, "-RTS", "--sandbox", "-f", format, "-t", "plain", "--wrap=none", ref}
	}}
}

// lynxReader reads HTML to plain text.
//
// -force_html is required: the input has no extension, and without it lynx
// treats it as text and dumps the markup. -display_charset and
// -assume_charset override lynx's default of writing ISO-8859-1, which would
// become replacement characters. -width=1024 stops the hard wrap at 74
// columns, and -nolist leaves out the list of link targets it appends.
func lynxReader() textReader {
	return textReader{name: "lynx", tool: "lynx", args: func(ref, _ string) []string {
		return []string{"-dump", "-nolist", "-force_html", "-width=1024", "-display_charset=utf-8", "-assume_charset=utf-8", ref}
	}}
}

// maxTextHeap is the most heap a reader whose runtime takes a ceiling is
// given, whatever the call's address space: a ceiling is a hard stop for an
// input that sends the reader into a runaway, and a runaway allocates as fast
// as it can until the host's memory is gone.
const maxTextHeap = 1 << 30

// heapCeiling returns the heap ceiling, spelled as the GHC runtime reads a
// size, for a run that may map address bytes: an eighth of it, at most
// maxTextHeap. It is an error for the result to be zero, which the runtime
// reads as no ceiling.
func heapCeiling(address uint64) (string, error) {
	heap := min(address/textHeapDivisor, maxTextHeap)
	if heap == 0 {
		return "", invalid("an address space of %d bytes leaves no heap", address)
	}
	for _, u := range []struct {
		suffix string
		size   uint64
	}{{"g", 1 << 30}, {"m", 1 << 20}, {"k", 1 << 10}} {
		if heap%u.size == 0 {
			return strconv.FormatUint(heap/u.size, 10) + u.suffix, nil
		}
	}
	return strconv.FormatUint(heap, 10), nil
}

// gatePDF checks for the header, which poppler allows within the first 1024
// bytes.
func gatePDF(in io.ReaderAt, size int64) error {
	head, err := readHeadAt(in, size, pdfSniffBytes)
	if err != nil {
		return err
	}
	if !bytes.Contains(head, []byte("%PDF-")) {
		return unrecognized("not a PDF")
	}
	return nil
}

// gateRTF checks for the opening group.
func gateRTF(in io.ReaderAt, size int64) error {
	head, err := readHeadAt(in, size, 5)
	if err != nil {
		return err
	}
	if !bytes.HasPrefix(head, []byte(`{\rtf`)) {
		return unrecognized("not an RTF file")
	}
	return nil
}

// The layout of a compound file (MS-CFB) that gateOLE reads.
const (
	oleHeaderLen    = 512
	oleSectorShift  = 0x1e
	oleFirstDir     = 0x30
	oleFirstDifat   = 0x44
	oleDifatCount   = 0x48
	oleDifatInHdr   = 0x4c
	oleDifatEntries = 109
	oleDirEntryLen  = 128
	oleEndOfChain   = 0xfffffffe
	oleMaxSector    = 0xfffffffa
	oleStreamType   = 2
	// maxOLEDifat is how many sectors of the extension of the FAT index are
	// followed, which reaches a file far larger than the input limit allows.
	maxOLEDifat = 256
)

var oleSignature = []byte{0xd0, 0xcf, 0x11, 0xe0, 0xa1, 0xb1, 0x1a, 0xe1}

// gateOLE checks for a compound file with a stream of one of the names, which
// is how the applications of the 97 formats mark their own. It walks the
// directory's sectors once, in the order the file chains them, reading at most
// maxOLEEntries entries and so at most as many sectors as hold them; a chain
// that returns to a sector it has been in, or leaves the file, ends the walk.
// The names of the red-black tree the entries form are not followed.
func gateOLE(streams ...string) func(io.ReaderAt, int64) error {
	return func(in io.ReaderAt, size int64) error {
		in = faultsOf(in)
		notFound := func(why string) error {
			return unrecognized(fmt.Sprintf("not a compound file with a %q stream: %s", streams[0], why))
		}
		if size < oleHeaderLen {
			return notFound("too short")
		}
		hdr := make([]byte, oleHeaderLen)
		if _, err := in.ReadAt(hdr, 0); err != nil {
			return err
		}
		if !bytes.HasPrefix(hdr, oleSignature) {
			return unrecognized("not a compound file")
		}
		shift := binary.LittleEndian.Uint16(hdr[oleSectorShift:])
		if shift != 9 && shift != 12 {
			return notFound("an unknown sector size")
		}
		secSize := int64(1) << shift
		perFAT := uint32(secSize / 4)
		// sectorAt reads sector n. A sector that is not in the file is
		// io.ErrUnexpectedEOF; any other error is the read's own.
		sector := make([]byte, secSize)
		sectorAt := func(n uint32) error {
			off := (int64(n) + 1) << shift
			if off+secSize > size {
				return io.ErrUnexpectedEOF
			}
			_, err := in.ReadAt(sector, off)
			return err
		}
		// fat returns the FAT entry of sector n: the sector the chain goes to.
		difat := make([]uint32, 0, oleDifatEntries)
		for i := range oleDifatEntries {
			difat = append(difat, binary.LittleEndian.Uint32(hdr[oleDifatInHdr+4*i:]))
		}
		next, extra := binary.LittleEndian.Uint32(hdr[oleFirstDifat:]), binary.LittleEndian.Uint32(hdr[oleDifatCount:])
		extended := false
		loadDifat := func() error {
			extended = true
			for range min(extra, maxOLEDifat) {
				if next >= oleMaxSector {
					break
				}
				if err := sectorAt(next); err != nil {
					return err
				}
				for i := range perFAT - 1 {
					difat = append(difat, binary.LittleEndian.Uint32(sector[4*i:]))
				}
				next = binary.LittleEndian.Uint32(sector[secSize-4:])
			}
			return nil
		}
		fat := make([]byte, secSize)
		fatIdx := ^uint32(0)
		follow := func(n uint32) (uint32, error) {
			idx := n / perFAT
			if idx != fatIdx {
				if int(idx) >= len(difat) && !extended {
					if err := loadDifat(); err != nil {
						return 0, err
					}
				}
				if int(idx) >= len(difat) || difat[idx] >= oleMaxSector {
					return 0, io.ErrUnexpectedEOF
				}
				if err := sectorAt(difat[idx]); err != nil {
					return 0, err
				}
				copy(fat, sector)
				fatIdx = idx
			}
			return binary.LittleEndian.Uint32(fat[4*(n%perFAT):]), nil
		}

		perDir := int(secSize / oleDirEntryLen)
		seen := map[uint32]bool{}
		scanned := 0
		for n := binary.LittleEndian.Uint32(hdr[oleFirstDir:]); n < oleMaxSector && scanned < maxOLEEntries; {
			if seen[n] {
				return notFound("the directory's chain returns to a sector")
			}
			seen[n] = true
			if err := sectorAt(n); err != nil {
				return outsideOr(err, notFound)
			}
			for e := 0; e < perDir && scanned < maxOLEEntries; e++ {
				scanned++
				ent := sector[e*oleDirEntryLen : (e+1)*oleDirEntryLen]
				nameLen := int(binary.LittleEndian.Uint16(ent[64:]))
				if ent[66] != oleStreamType || nameLen < 2 || nameLen > 64 {
					continue
				}
				units := make([]uint16, nameLen/2-1)
				for i := range units {
					units[i] = binary.LittleEndian.Uint16(ent[2*i:])
				}
				name := string(utf16.Decode(units))
				if slices.Contains(streams, name) {
					return nil
				}
			}
			var err error
			if n, err = follow(n); err != nil {
				return outsideOr(err, notFound)
			}
		}
		return notFound("no such stream among the first directory entries")
	}
}

// outsideOr returns the refusal of a compound file whose chain leaves the
// file when err says so, and err itself, a failed read, otherwise.
func outsideOr(err error, refuse func(string) error) error {
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return refuse("the directory leaves the file")
	}
	return err
}

// readHeadAt returns the first n bytes of the input, or fewer for a shorter
// one.
func readHeadAt(in io.ReaderAt, size int64, n int) ([]byte, error) {
	head := make([]byte, min(size, int64(n)))
	if _, err := faultsOf(in).ReadAt(head, 0); err != nil && err != io.EOF {
		return nil, err
	}
	return head, nil
}

// runTextTool runs the program of reader over f, sending its standard output
// to sink. The program reads the input through the descriptor f holds, and
// where the Processor confines render runs, runs confined to it and a
// directory of its own.
func (p *Processor) runTextTool(ctx context.Context, m *meter, reader textReader, f *os.File, abs string, id fileID, limits textLimits, sink *textSink) error {
	dir, release, err := p.inputDir()
	if err != nil {
		return err
	}
	defer release()
	ref, err := inputRef(dir, abs)
	if err != nil {
		return err
	}
	run, err := p.runTempDir()
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(run) }()
	heap, err := heapCeiling(limits.rlimits.Address)
	if err != nil {
		return err
	}
	args := reader.args(ref, heap)
	ctx = withRunLimits(withRenderRun(withStdout(ctx, sink), renderRun{dir: run}), limits.rlimits)
	_, err = p.env(m, f).pinnedTo(f, id, "while it was read").run(ctx, reader.tool, args...)
	return err
}
