package media

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"syscall"
)

// The sentinel errors: test for them with errors.Is. The package
// documentation's Errors section sets them side by side and says what else a
// call can return.
var (
	// ErrUnsupportedType is returned by Open when the file's type, as its
	// bytes or OpenOptions.Type name it, is not in Config.Types, or when its
	// bytes are of no type the package recognizes; and by OpenDocument and
	// RenderSVG for a file that is not of a type Config.RenderTypes lists and
	// names, by ExtractText for a type not in Config.TextTypes or a file
	// whose bytes are not of the type named, by ReadMetadata as the error of
	// a file exiftool found no type for, and by ProbeStreams for a file of no
	// container among the demuxers it may use. Retrying the same call cannot succeed; for a type its bytes do not
	// identify (see Types), naming it in OpenOptions.Type can.
	ErrUnsupportedType = errors.New("unsupported media type")

	// ErrTooLarge is returned when an input, or the work a call asks of it,
	// is over a limit: one of Config.Caps, a fixed limit listed at Caps,
	// Resources.Disk, for the sampled frames of a video call and for an
	// animation too large to write as one file, a transcode's
	// TranscodeLimits.OutputBytes, a file ExtractText reads that is over
	// 256 MiB or a zip package over its entry or decompressed-size limit, the
	// files of a DetectType or ReadMetadata call that total more than
	// BatchLimits.MaxBytes, or output of a tool of those calls and
	// ProbeStreams over the cap on what it may print.
	// Retrying the same call on the same
	// Processor cannot succeed; a smaller selection or Encoding, or higher
	// limits, may.
	ErrTooLarge = errors.New("input too large")

	// ErrTimeLimit is returned when a tool run reached a time limit:
	// ImageMagick's limit for one image (Resources.TimeLimit), the sandbox's
	// CPU-time limit (Resources.CPUTime, or a transcode's
	// TranscodeLimits.CPUTime or a text extraction's TextLimits.CPUTime), a
	// transcode's TranscodeLimits.WallTime, a text extraction's
	// TextLimits.WallTime, a run of DetectType or ReadMetadata that passed
	// BatchLimits.WallTime or BatchLimits.CPUTime or their defaults, ProbeStreams' WallTime, or a
	// frame compositor's wait of Resources.TimeLimit for a frame to be
	// consumed. It wraps the run's *ToolError when the tool failed. A retry
	// can succeed with larger limits or on a less loaded host.
	ErrTimeLimit = errors.New("time limit exceeded")

	// ErrClosed is returned by Open, OpenDocument, RenderSVG, ExtractText,
	// DetectType, ReadMetadata and ProbeStreams on
	// a closed Processor, by Encode and Transcode on a closed Source and by Render on a
	// closed Document. Retrying cannot succeed; open a new Source or create a new
	// Processor.
	ErrClosed = errors.New("closed")

	// ErrInputChanged is returned when the file is not the one that was
	// opened, or has changed since: by Source.Encode and Source.Transcode,
	// and by Processor.Open when the file is replaced while it is being
	// opened. A change is one of its size, modification time or status-change
	// time, which a chmod, a new link or an unlink also moves. It is the
	// expected result when a file is replaced under a long-lived Source. Retrying on the same Source
	// cannot succeed; opening the file again can.
	ErrInputChanged = errors.New("input changed")

	// ErrMalformed is returned by ExtractText and ProbeStreams (for a container
	// a demuxer recognized and failed to read), and as the error of one file of
	// ReadMetadata when exiftool reports one for it, when the file is of the type
	// it was read as, as far as its bytes say, but cannot be read as it:
	// ill-formed XML, a package without a part its type requires, or a
	// message with a malformed header or no multipart boundary. It is the
	// file that is wrong, not the call, and not the host: an operating system
	// error, a tool's failure (a *ToolError) and a limit (ErrTooLarge) are
	// not it. Retrying the same call cannot succeed.
	ErrMalformed = errors.New("malformed input")

	// ErrInvalidRequest is returned when the call is wrong rather than the
	// file's content: an input path that is not a regular file (a directory,
	// FIFO or device), no Encoding or one with a value out of range, a Region
	// outside the frame, a FrameSelection that does not apply to the Source's
	// kind or names a frame or time that does not exist, an
	// OpenOptions.Orientation out of range or given for a video, an output
	// directory that is missing or not empty, an Animate Encoding that
	// cannot hold the frames selected (more than one frame in a format other
	// than WebP, or several images of a still), or a Transcode of a Source
	// that is not a video, or one that is incomplete, out of range, names an
	// encoder its container does not hold or a stream of the wrong kind, a
	// DetectType or ReadMetadata call of no file or of more than
	// BatchLimits.MaxInputs, or one the Processor was not configured for.
	// Retrying the same call cannot succeed.
	ErrInvalidRequest = errors.New("invalid request")
)

// malformed returns err as a failure of the file to be read as its type,
// wrapping ErrMalformed and err, unless err is not the file's fault: a read
// of the input that failed, the caller's context ending, or a limit.
func malformed(err error) error {
	var re *readError
	if errors.As(err, &re) || errors.Is(err, ErrTooLarge) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrMalformed, err)
}

// readError is a failure to read the input, which says nothing about its
// bytes: the host's error, which a retry may not repeat.
type readError struct{ err error }

func (e *readError) Error() string { return "reading the input: " + withoutPath(e.err).Error() }
func (e *readError) Unwrap() error { return e.err }

// faultReaderAt marks the failures of r as readErrors. The end of the data is
// not one: a short input is the input's own fault.
type faultReaderAt struct{ r io.ReaderAt }

func (f faultReaderAt) ReadAt(p []byte, off int64) (int, error) {
	n, err := f.r.ReadAt(p, off)
	var re *readError
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF && !errors.As(err, &re) &&
		!errors.Is(err, ErrTooLarge) {
		err = &readError{err}
	}
	return n, err
}

// faultsOf returns r with its failures marked.
func faultsOf(r io.ReaderAt) io.ReaderAt {
	if f, ok := r.(faultReaderAt); ok {
		return f
	}
	return faultReaderAt{r}
}

// invalid returns an error wrapping ErrInvalidRequest, with the message.
func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidRequest, fmt.Sprintf(format, args...))
}

// ToolError is a tool run that failed: the tool exited with a non-zero status
// or was killed by a signal. Find it with errors.As. The usual cause is a
// file the decoder cannot read, but a ToolError alone does not say so. A tool
// killed at the sandbox's CPU limit also wraps ErrTimeLimit.
type ToolError struct {
	// Tool names the tool, such as "magick" or "ffmpeg".
	Tool string
	// ExitCode is the tool's exit status, or -1 when a signal killed it.
	ExitCode int
	// Signal is the signal that killed the tool, or 0.
	Signal syscall.Signal
	// Stderr is the start and end of the tool's standard error: at most the
	// first 512 bytes and the last 4 KiB, with a note of what was dropped
	// between them. It can quote the input, so it is for operators' logs
	// only, and Error leaves it out.
	Stderr []byte
}

// Error names the tool and how it ended, and nothing of its output.
func (e *ToolError) Error() string {
	if e.Signal != 0 {
		return fmt.Sprintf("%s: killed by signal: %s", e.Tool, e.Signal)
	}
	return fmt.Sprintf("%s: exit status %d", e.Tool, e.ExitCode)
}

// Stderr returns the standard error of the failed tool run that err wraps,
// which is the Stderr field of its *ToolError, or nil when err wraps none.
// ToolError.Stderr says what the bytes may contain and who may see them.
func Stderr(err error) []byte {
	var te *ToolError
	if errors.As(err, &te) {
		return te.Stderr
	}
	return nil
}

// withoutPath returns err without the path of the file operation that
// failed, keeping its cause: errors.Is(err, fs.ErrNotExist) still holds.
func withoutPath(err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	return err
}
