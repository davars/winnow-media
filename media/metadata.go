package media

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

// messageText is how much of a tool's own message an error quotes.
const messageText = 200

// quoted returns a tool's message for an error: its first messageText bytes,
// cut on a rune, with control characters replaced.
func quoted(s string) string {
	if len(s) > messageText {
		s = strings.ToValidUTF8(s[:messageText], "") + "..."
	}
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, strings.TrimSpace(s))
}

// TypeOptions say how DetectType reads files.
type TypeOptions struct {
	// Limits bound the call.
	Limits BatchLimits
}

// TypeResult is the answer for one file of DetectType.
type TypeResult struct {
	// Type is libmagic's media type for the file, as file prints it with
	// --mime-type. It is libmagic's label, not a type of Types: it can be
	// "application/octet-stream", "inode/x-empty" or a vendor type nothing
	// else in this package knows. It is empty when Err is set.
	Type string
	// Err is why the file has no type: it could not be opened (it is missing,
	// or not a regular file, which is ErrInvalidRequest), a run of it reached a
	// limit (ErrTimeLimit, ErrTooLarge), the tool failed on it (a *ToolError),
	// it changed during the call (ErrInputChanged), or file printed no type for
	// it.
	Err error
}

// DetectType reports libmagic's media type for each file at paths, which may
// be relative, in order. It runs file once over all of them, with
// --mime-type, --brief and -L, which the tool needs to follow the descriptors
// it is given, and reads each file only through the descriptor it opened. The
// Processor must have been created with Config.TypeDetection.
//
// A file is a regular file of any size within opts.Limits; Config.Caps does
// not apply. The call refuses more than opts.Limits.MaxInputs files with
// ErrInvalidRequest and files that total more than opts.Limits.MaxBytes with
// ErrTooLarge, and its error is ErrClosed, ErrInvalidRequest, ErrTooLarge or
// ctx's error; every other failure is the result's of the file it concerns, so
// one bad file does not fail the others.
//
// If the run over all the files fails or answers only some, each file without
// an answer is run again alone, so a file that makes file fail loses only its
// own answer and an answer never depends on which files it was called with.
// A file with a result is not run again.
//
// The Usage covers every tool run of the call, also when it fails.
func (p *Processor) DetectType(ctx context.Context, paths []string, opts TypeOptions) ([]TypeResult, Usage, error) {
	if !p.beginOpen() {
		return nil, Usage{}, fmt.Errorf("detect type: processor: %w", ErrClosed)
	}
	defer p.opening.Done()
	if !p.typing {
		return nil, Usage{}, invalid("detect type: Config.TypeDetection is not set")
	}
	var m meter
	out, err := runBatch(ctx, p, &m, paths, opts.Limits, typeTool)
	if err != nil {
		return nil, m.usage, fmt.Errorf("detect type: %w", err)
	}
	results := make([]TypeResult, len(out))
	for i, o := range out {
		results[i] = TypeResult{Type: o.answer, Err: o.err}
	}
	return results, m.usage, nil
}

var typeTool = batchTool[string]{
	name: "file",
	args: func(refs []string) []string {
		return append([]string{"--mime-type", "--brief", "-L", "--"}, refs...)
	},
	parse: func(stdout []byte, refs []string) ([]*batchOutcome[string], error) {
		lines := strings.Split(strings.TrimRight(string(stdout), "\n"), "\n")
		if len(lines) != len(refs) {
			return nil, fmt.Errorf("file printed %d lines for %d inputs", len(lines), len(refs))
		}
		out := make([]*batchOutcome[string], len(lines))
		for i, line := range lines {
			line = strings.TrimSpace(line)
			// file exits 0 when it cannot read an input and prints why in
			// the type's place, which is not a media type's shape.
			if !mediaType.MatchString(line) {
				out[i] = &batchOutcome[string]{err: fmt.Errorf("file gave no type: %s", quoted(line))}
				continue
			}
			out[i] = &batchOutcome[string]{answer: line}
		}
		return out, nil
	},
}

// MetadataOptions say how ReadMetadata reads files.
type MetadataOptions struct {
	// Fast is exiftool's speed option: 0 reads everything, 1 is -fast, which
	// does not look past the image data for trailers, and 2 is -fast2, which
	// also skips MakerNotes. At most 2.
	Fast int
	// Exclude names the tag groups left out of the result, as exiftool names
	// them in its family 0 or 1 ("System", "File", "ExifTool", "EXIF"),
	// compared without regard to case; "all" is refused. Each is passed to
	// exiftool as --0Group:all --1Group:all, in the order given, so that it
	// matches no other family's group of that name, except File and ExifTool:
	// the library reads the type from the first and exiftool's error for a file
	// from the second, so it never asks exiftool to leave them out and drops
	// their tags itself. A name must
	// be letters and digits. The File tags FileName and Directory are never
	// returned, whatever Exclude says: they name the descriptor the file was
	// read through, not the file.
	Exclude []string
	// Type asks for each file's MIMEType: exiftool's own opinion of the file's
	// type, which tells a camera raw file from the TIFF libmagic calls it. Type
	// does not change Tags.
	Type bool
	// Limits bound the call.
	Limits BatchLimits
}

// MetadataResult is the answer for one file of ReadMetadata.
type MetadataResult struct {
	// Tags are the file's tags, as exiftool prints them with -json and -G0:
	// keyed "Group:Name", each value the JSON exiftool printed for it, so a
	// number stays a number. Tags with no value, and tags exiftool could only
	// show as "(Binary data N bytes...)", are left out. It is empty, not nil,
	// for a file exiftool reads and finds no tag in.
	Tags map[string]json.RawMessage
	// MIMEType is exiftool's File:MIMEType, set only with
	// MetadataOptions.Type, and empty for a file exiftool gives none.
	MIMEType string
	// Err is why the file has no tags: exiftool reported an error for it, with
	// its message, wrapping ErrUnsupportedType for the errors that say it found no
	// type for the file ("Unknown file type", "File is empty", a file of one
	// repeated byte), and
	// ErrMalformed for any other; a run of it reached a
	// limit (ErrTimeLimit, ErrTooLarge), the tool failed on it (a *ToolError),
	// it changed during the call (ErrInputChanged), or it could not be opened
	// (as for TypeResult).
	Err error
}

// ReadMetadata reads the tags of each file at paths, which may be relative,
// in order, with one exiftool run over all of them, and reads each file only
// through the descriptor it opened. The Processor must have been created with
// Config.Metadata. The tool is run with -json and -G0, opts.Fast and
// opts.Exclude, and the files are named after --.
//
// Limits, errors and the rerun of a file the run could not answer are those
// of DetectType; a file exiftool names in no entry of its output is run
// alone, and an entry for a file that exiftool could not read is the file's
// error.
//
// The Usage covers every tool run of the call, also when it fails.
func (p *Processor) ReadMetadata(ctx context.Context, paths []string, opts MetadataOptions) ([]MetadataResult, Usage, error) {
	if !p.beginOpen() {
		return nil, Usage{}, fmt.Errorf("read metadata: processor: %w", ErrClosed)
	}
	defer p.opening.Done()
	if !p.metadata {
		return nil, Usage{}, invalid("read metadata: Config.Metadata is not set")
	}
	tool, err := metadataTool(opts)
	if err != nil {
		return nil, Usage{}, fmt.Errorf("read metadata: %w", err)
	}
	var m meter
	out, err := runBatch(ctx, p, &m, paths, opts.Limits, tool)
	if err != nil {
		return nil, m.usage, fmt.Errorf("read metadata: %w", err)
	}
	results := make([]MetadataResult, len(out))
	for i, o := range out {
		results[i] = o.answer
		results[i].Err = o.err
	}
	return results, m.usage, nil
}

// mediaType is the shape of a type/subtype name (RFC 6838): file's answer when
// it has one.
// A label may carry parameters, as in "application/grib;edition=1".
var mediaType = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9!#$&^_.+-]*/[A-Za-z0-9][A-Za-z0-9!#$&^_.+-]*(; ?[A-Za-z0-9_.-]+=[^\s;]+)*$`)

var groupName = regexp.MustCompile(`^[A-Za-z0-9]+$`)

// binaryPlaceholder matches exiftool's stand-in for a binary-valued tag.
var binaryPlaceholder = regexp.MustCompile(`^\(Binary data \d+ bytes`)

// metadataTool returns the exiftool run for opts.
func metadataTool(opts MetadataOptions) (batchTool[MetadataResult], error) {
	if opts.Fast < 0 || opts.Fast > 2 {
		return batchTool[MetadataResult]{}, invalid("Fast %d is not in 0 to 2", opts.Fast)
	}
	args := []string{"-json"}
	switch opts.Fast {
	case 1:
		args = append(args, "-fast")
	case 2:
		args = append(args, "-fast2")
	}
	args = append(args, "-G0")
	var dropFile, dropExifTool bool
	for _, g := range opts.Exclude {
		if !groupName.MatchString(g) || strings.EqualFold(g, "all") {
			return batchTool[MetadataResult]{}, invalid("Exclude: %q is not a group name", g)
		}
		switch {
		case strings.EqualFold(g, "File"):
			dropFile = true
		case strings.EqualFold(g, "ExifTool"):
			dropExifTool = true
		default:
			args = append(args, "--0"+g+":all", "--1"+g+":all")
		}
	}
	args = append(args, "--")
	return batchTool[MetadataResult]{
		name:             "exiftool",
		exitOKWithOutput: true,
		args:             func(refs []string) []string { return append(slices.Clone(args), refs...) },
		parse: func(stdout []byte, refs []string) ([]*batchOutcome[MetadataResult], error) {
			out, err := parseExiftool(stdout, refs, opts.Type, dropFile)
			if err == nil && dropExifTool {
				for _, o := range out {
					if o != nil {
						maps.DeleteFunc(o.answer.Tags, func(k string, _ json.RawMessage) bool { return strings.HasPrefix(k, "ExifTool:") })
					}
				}
			}
			return out, err
		},
	}, nil
}

// parseExiftool reads exiftool's output for refs: a JSON array with an object
// for each file, named by its SourceFile.
func parseExiftool(stdout []byte, refs []string, wantType, dropFile bool) ([]*batchOutcome[MetadataResult], error) {
	var entries []map[string]json.RawMessage
	if err := json.Unmarshal(stdout, &entries); err != nil {
		return nil, fmt.Errorf("parsing exiftool output: %w", err)
	}
	byRef := make(map[string]map[string]json.RawMessage, len(entries))
	for _, e := range entries {
		var src string
		if err := json.Unmarshal(e["SourceFile"], &src); err != nil {
			return nil, fmt.Errorf("parsing exiftool output: an entry without SourceFile")
		}
		if _, dup := byRef[src]; !dup {
			byRef[src] = e
		}
	}
	out := make([]*batchOutcome[MetadataResult], len(refs))
	for i, ref := range refs {
		e, ok := byRef[ref]
		if !ok {
			continue
		}
		var size int
		for k, v := range e {
			size += len(k) + len(v)
		}
		if size > batchOutputBase {
			out[i] = &batchOutcome[MetadataResult]{err: errAnswerTooLarge()}
			continue
		}
		res := MetadataResult{Tags: make(map[string]json.RawMessage, len(e))}
		var failure string
		for k, v := range e {
			switch {
			case k == "SourceFile", k == "File:FileName", k == "File:Directory":
			case k == "ExifTool:Error":
				_ = json.Unmarshal(v, &failure)
			case k == "File:MIMEType" && wantType:
				_ = json.Unmarshal(v, &res.MIMEType)
				if !dropFile {
					res.Tags[k] = v
				}
			case dropFile && strings.HasPrefix(k, "File:"):
			case emptyOrBinary(v):
			default:
				res.Tags[k] = v
			}
		}
		if failure != "" {
			kind := ErrMalformed
			if noType(failure) {
				kind = ErrUnsupportedType
			}
			out[i] = &batchOutcome[MetadataResult]{err: fmt.Errorf("%w: exiftool: %s", kind, quoted(failure))}
			continue
		}
		out[i] = &batchOutcome[MetadataResult]{answer: res}
	}
	return out, nil
}

// emptyOrBinary reports whether a tag value is left out of the result: null,
// or a string that is exiftool's placeholder for binary data.
func emptyOrBinary(v json.RawMessage) bool {
	if len(v) == 0 || bytes.Equal(v, []byte("null")) {
		return true
	}
	if v[0] != '"' {
		return false
	}
	var s string
	return json.Unmarshal(v, &s) == nil && binaryPlaceholder.MatchString(s)
}

// noType reports whether exiftool's error says it found no type for the file,
// as against a file of a type that it could not read.
func noType(msg string) bool {
	msg = strings.TrimSpace(msg)
	if msg == "Unknown file type" || msg == "File is empty" || strings.HasPrefix(msg, "File header is all ") || strings.HasPrefix(msg, "Entire file is ") {
		return true
	}
	return strings.HasPrefix(msg, "First ") && strings.Contains(msg, " of file is ")
}
