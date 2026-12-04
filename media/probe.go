package media

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// ProbeOptions say how ProbeStreams reads a file.
type ProbeOptions struct {
	// Formats are the ffmpeg demuxers the probe may use, by name ("mov",
	// "matroska", "mpegts"), and a file of any other container is refused with
	// ErrUnsupportedType. Nil means the demuxers of the video types of
	// Types, which is what Open reads. A name must be lower-case letters,
	// digits and underscores.
	Formats []string
	// WallTime is the wall-clock time the run may take. Zero means
	// Resources.TimeLimit. Over it the call fails with ErrTimeLimit.
	WallTime time.Duration
}

// Rate is a frame rate as ffprobe prints it, a fraction of frames over
// seconds; its zero value is no rate.
type Rate struct {
	Num, Den int64
}

// String returns the rate as ffprobe prints it, "30000/1001", and "0/0" for
// none.
func (r Rate) String() string { return fmt.Sprintf("%d/%d", r.Num, r.Den) }

// Stream is one stream of a file as ffprobe describes it.
type Stream struct {
	// Index is the stream's index in the container.
	Index int
	// Kind is ffprobe's codec_type: "video", "audio", "subtitle", "data" or
	// "attachment".
	Kind string
	// Codec is ffprobe's codec_name, empty for a codec it does not name. Tag
	// is the codec's tag as ffprobe spells it (codec_tag_string), such as
	// "avc1" or "drmi".
	Codec, Tag string
	// Width and Height are the size of a video stream's frames, zero where
	// the stream has none.
	Width, Height int
	// Frames is the frame count the container declares, zero when it
	// declares none.
	Frames int64
	// Duration is the stream's duration, zero when it has none.
	Duration time.Duration
	// AvgFrameRate and RFrameRate are ffprobe's avg_frame_rate and
	// r_frame_rate.
	AvgFrameRate, RFrameRate Rate
	// AttachedPic is set for a stream that is a picture attached to the
	// file, such as cover art, which is not part of its timeline.
	AttachedPic bool
}

// Streams is what ffprobe reports of a file.
type Streams struct {
	// Format is ffprobe's format_name: the demuxer that read the file and
	// its aliases, comma-separated ("mov,mp4,m4a,3gp,3g2,mj2").
	Format string
	// Duration is the container's duration, zero when it has none.
	Duration time.Duration
	// Streams lists the streams in container order.
	Streams []Stream
}

var demuxerName = regexp.MustCompile(`^[a-z0-9_]+$`)

// probeFormats returns the default demuxers of ProbeStreams: those of the
// video types in the type table, sorted and without repeats.
func probeFormats() []string {
	var names []string
	for _, e := range typeTable {
		if e.video {
			names = append(names, e.readers()...)
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// ProbeStreams describes the container and streams of the file at path, which
// may be relative, with one ffprobe run, which reads the file only through the
// descriptor opened. The file is a regular file of at most 1 TiB, else
// ErrTooLarge; Config.Caps does not apply.
//
// The run may open no protocol but the file protocol and may use only the
// demuxers of opts.Formats, so a file that names another input (a playlist,
// a URL) or is of another container is not followed or read; it is refused with
// ErrUnsupportedType when ffprobe finds no container among the demuxers, and
// with ErrMalformed when a demuxer recognizes the file and fails to read it, as
// with a truncated MP4 or Matroska file. A demuxer that fails without saying why
// (a truncated AVI) is not told from no container, and is ErrUnsupportedType. An empty Formats, other than nil, and a negative WallTime are
// refused with ErrInvalidRequest. Other errors wrap ErrClosed, ErrTooLarge
// (more than ffprobe's output cap), ErrTimeLimit, ErrInputChanged, or are a
// *ToolError.
//
// The Usage covers the tool run, also when it fails.
func (p *Processor) ProbeStreams(ctx context.Context, path string, opts ProbeOptions) (Streams, Usage, error) {
	if !p.beginOpen() {
		return Streams{}, Usage{}, fmt.Errorf("probe streams: processor: %w", ErrClosed)
	}
	defer p.opening.Done()
	if opts.WallTime < 0 {
		return Streams{}, Usage{}, invalid("probe streams: WallTime is negative: %v", opts.WallTime)
	}
	formats := opts.Formats
	if formats == nil {
		formats = probeFormats()
	}
	for _, f := range formats {
		if !demuxerName.MatchString(f) {
			return Streams{}, Usage{}, invalid("probe streams: Formats: %q is not a demuxer name", f)
		}
	}
	if len(formats) == 0 {
		return Streams{}, Usage{}, invalid("probe streams: Formats is empty")
	}
	tool := batchTool[Streams]{
		name: "ffprobe",
		args: func(refs []string) []string {
			return []string{
				"-v", "error", "-protocol_whitelist", "file", "-format_whitelist", strings.Join(formats, ","),
				"-print_format", "json", "-show_streams", "-show_format", refs[0],
			}
		},
		parse: func(stdout []byte, _ []string) ([]*batchOutcome[Streams], error) {
			s, err := parseStreams(stdout)
			if err != nil {
				return nil, err
			}
			return []*batchOutcome[Streams]{{answer: s}}, nil
		},
	}
	var m meter
	out, err := runBatch(ctx, p, &m, []string{path}, BatchLimits{MaxInputs: 1, WallTime: opts.WallTime}, tool)
	if err == nil && out[0].err != nil {
		err = out[0].err
		err = probeError(err)
	}
	if err != nil {
		return Streams{}, m.usage, fmt.Errorf("probe streams: %w", err)
	}
	return out[0].answer, m.usage, nil
}

type streamsJSON struct {
	Streams []struct {
		Index          int    `json:"index"`
		CodecType      string `json:"codec_type"`
		CodecName      string `json:"codec_name"`
		CodecTagString string `json:"codec_tag_string"`
		Width          int    `json:"width"`
		Height         int    `json:"height"`
		Frames         string `json:"nb_frames"`
		Duration       string `json:"duration"`
		AvgFrameRate   string `json:"avg_frame_rate"`
		RFrameRate     string `json:"r_frame_rate"`
		Disposition    struct {
			AttachedPic int `json:"attached_pic"`
		} `json:"disposition"`
	} `json:"streams"`
	Format struct {
		Name     string `json:"format_name"`
		Duration string `json:"duration"`
	} `json:"format"`
}

func parseStreams(out []byte) (Streams, error) {
	var p streamsJSON
	if err := json.Unmarshal(out, &p); err != nil {
		return Streams{}, fmt.Errorf("parsing probe output: %w", err)
	}
	s := Streams{Format: p.Format.Name, Duration: probeSeconds(p.Format.Duration)}
	for _, o := range p.Streams {
		frames, _ := strconv.ParseInt(o.Frames, 10, 64)
		s.Streams = append(s.Streams, Stream{
			Index: o.Index, Kind: o.CodecType, Codec: o.CodecName, Tag: o.CodecTagString,
			Width: o.Width, Height: o.Height, Frames: max(frames, 0), Duration: probeSeconds(o.Duration),
			AvgFrameRate: parseProbeRate(o.AvgFrameRate), RFrameRate: parseProbeRate(o.RFrameRate),
			AttachedPic: o.Disposition.AttachedPic != 0,
		})
	}
	return s, nil
}

// probeSeconds reads a duration in seconds as ffprobe prints it; zero when it
// is missing or not a positive number that fits.
func probeSeconds(s string) time.Duration {
	sec, err := strconv.ParseFloat(s, 64)
	if err != nil || !(sec > 0) || sec > float64(math.MaxInt64/int64(time.Second)) {
		return 0
	}
	return time.Duration(math.Round(sec * float64(time.Second)))
}

// parseProbeRate reads "30000/1001"; zero for anything else.
func parseProbeRate(s string) Rate {
	n, d, ok := strings.Cut(s, "/")
	if !ok {
		return Rate{}
	}
	num, err1 := strconv.ParseInt(n, 10, 64)
	den, err2 := strconv.ParseInt(d, 10, 64)
	if err1 != nil || err2 != nil || num < 0 || den < 0 {
		return Rate{}
	}
	return Rate{num, den}
}

// demuxerLine matches the line ffprobe starts a message with when a demuxer
// that recognized the file reports it.
var demuxerLine = regexp.MustCompile(`(?m)^\[[a-z0-9_,]+ @ `)

// probeError classifies a failed ffprobe run. A container a demuxer
// recognized and then failed to read (it names itself in the log) is
// ErrMalformed, whatever the failure: invalid data, a premature end, an I/O
// error. A container outside the demuxers it was given, or none recognized, is
// ErrUnsupportedType. A demuxer that fails without logging, as the AVI one
// does on a truncated header, is not told from no container.
func probeError(err error) error {
	var te *ToolError
	if !errors.As(err, &te) || te.Signal != 0 || te.ExitCode <= 0 || errors.Is(err, ErrTimeLimit) {
		return err
	}
	stderr := string(te.Stderr)
	switch {
	case strings.Contains(stderr, "not on whitelist"):
	case demuxerLine.MatchString(stderr):
		return fmt.Errorf("%w: the container is damaged or truncated: %w", ErrMalformed, err)
	case !probeRefused(err):
		return err
	}
	return fmt.Errorf("%w: not a file of a container the probe may read", ErrUnsupportedType)
}
