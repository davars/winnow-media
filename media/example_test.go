// Examples defer Close as a caller would, without reading its error.
//
//nolint:errcheck
package media_test

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/davars/winnow-media/media"
)

// The whole path: a Processor, a file opened and described, and one Encode.
// The README carries a copy of this function's body.
func Example() {
	ctx := context.Background()
	p, err := media.NewProcessor(ctx, media.Config{})
	if err != nil {
		log.Fatal(err)
	}
	defer p.Close()

	// Open admits the file by its bytes and decodes nothing.
	src, _, err := p.Open(ctx, "photo.heic", media.OpenOptions{})
	if err != nil {
		log.Fatal(err)
	}
	defer src.Close()
	info := src.Info()
	fmt.Printf("%s %s, %dx%d\n", info.Kind, info.Type, info.Width, info.Height)

	// Encode writes into an empty directory: here the first frame or image,
	// upright and in sRGB, as a WebP of at most 1024 pixels a side.
	dir, err := os.MkdirTemp("", "out")
	if err != nil {
		log.Fatal(err)
	}
	images, _, err := src.Encode(ctx, dir, media.Select{},
		media.Encoding{Format: media.WebP, MaxEdge: 1024})
	if err != nil {
		log.Fatal(err)
	}
	for _, img := range images {
		fmt.Printf("%s: %dx%d\n", filepath.Join(dir, img.Name), img.Width, img.Height)
	}
}

// Extracting the largest embedded JPEG of a camera raw file, from the byte
// ranges an EXIF reader reported, and reading it like any other file.
func ExampleProcessor_ExtractPreview() {
	ctx := context.Background()
	p, err := media.NewProcessor(ctx, media.Config{})
	if err != nil {
		log.Fatal(err)
	}
	defer p.Close()

	dir, err := os.MkdirTemp("", "preview")
	if err != nil {
		log.Fatal(err)
	}
	candidates := []media.PreviewCandidate{{Offset: 1_048_576, Length: 2_097_152}, {Offset: 512, Length: 9_000}}
	pv, _, err := p.ExtractPreview(ctx, "photo.nef", dir, candidates, media.PreviewOptions{})
	if err != nil {
		log.Fatal(err)
	}
	if pv.Candidate < 0 {
		fmt.Println("no embedded preview; read the file itself")
		return
	}
	// The copy is an ordinary JPEG. If it records no orientation, OpenOptions
	// gives it the original file's, here 6.
	src, _, err := p.Open(ctx, filepath.Join(dir, pv.Name), media.OpenOptions{Orientation: 6})
	if err != nil {
		log.Fatal(err)
	}
	defer src.Close()
	fmt.Printf("candidate %d, %dx%d\n", pv.Candidate, pv.Width, pv.Height)
}

// Reading a spreadsheet as text: the Processor is told which types to read,
// the caller names the file's type, and the text is written into an empty
// directory, capped.
func ExampleProcessor_ExtractText() {
	ctx := context.Background()
	p, err := media.NewProcessor(ctx, media.Config{
		TextTypes: []string{"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"},
	})
	if err != nil {
		log.Fatal(err)
	}
	defer p.Close()

	dir, err := os.MkdirTemp("", "text")
	if err != nil {
		log.Fatal(err)
	}
	text, _, err := p.ExtractText(ctx, "budget.xlsx", dir, media.TextOptions{
		Type:     "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
		MaxBytes: 1 << 20,
	})
	if errors.Is(err, media.ErrUnsupportedType) {
		fmt.Println("not a spreadsheet")
		return
	}
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("%s: %d characters by %s, truncated: %v\n", filepath.Join(dir, text.Name), text.Chars, text.Reader, text.Truncated)
}

// Typing and describing files in batches: DetectType and ReadMetadata take
// several files in one tool run and give each its own answer or error, and a
// file exiftool types differently from libmagic is a camera raw file.
// ProbeStreams describes one file's streams.
func ExampleProcessor_ReadMetadata() {
	ctx := context.Background()
	p, err := media.NewProcessor(ctx, media.Config{TypeDetection: true, Metadata: true})
	if err != nil {
		log.Fatal(err)
	}
	defer p.Close()

	paths := []string{"a.jpg", "b.nef", "c.mp4"}
	types, _, err := p.DetectType(ctx, paths, media.TypeOptions{})
	if err != nil {
		log.Fatal(err)
	}
	meta, _, err := p.ReadMetadata(ctx, paths, media.MetadataOptions{
		Fast: 2, Exclude: []string{"System", "File", "ExifTool"}, Type: true,
	})
	if err != nil {
		log.Fatal(err)
	}
	for i, path := range paths {
		if types[i].Err != nil || meta[i].Err != nil {
			fmt.Printf("%s: %v %v\n", path, types[i].Err, meta[i].Err)
			continue
		}
		fmt.Printf("%s: libmagic %s, exiftool %s, %d tags\n", path, types[i].Type, meta[i].MIMEType, len(meta[i].Tags))
	}

	streams, _, err := p.ProbeStreams(ctx, "c.mp4", media.ProbeOptions{})
	if errors.Is(err, media.ErrUnsupportedType) {
		fmt.Println("not a container the probe reads")
		return
	}
	if err != nil {
		log.Fatal(err)
	}
	for _, s := range streams.Streams {
		fmt.Println(s.Index, s.Kind, s.Codec, s.AvgFrameRate)
	}
}

// Drawing a PDF's pages: the Processor is told to render PDFs, the document is
// admitted and its pages described, and Render writes the pages it selects as
// PNGs, which Open reads like any other file.
func ExampleDocument_Render() {
	ctx := context.Background()
	p, err := media.NewProcessor(ctx, media.Config{RenderTypes: []string{"application/pdf"}})
	if err != nil {
		log.Fatal(err)
	}
	defer p.Close()

	doc, _, err := p.OpenDocument(ctx, "report.pdf", media.DocumentOptions{})
	if err != nil {
		log.Fatal(err)
	}
	defer doc.Close()
	fmt.Printf("%d pages\n", len(doc.Info().Pages))

	// The first page with its long edge 2048 pixels, as pdftoppm draws it.
	dir, err := os.MkdirTemp("", "pages")
	if err != nil {
		log.Fatal(err)
	}
	rasters, _, err := doc.Render(ctx, dir, media.Indices(0), media.LongEdge(2048))
	if err != nil {
		log.Fatal(err)
	}
	src, _, err := p.Open(ctx, filepath.Join(dir, rasters[0].Name), media.OpenOptions{})
	if err != nil {
		log.Fatal(err)
	}
	defer src.Close()
	fmt.Printf("page %d: %dx%d\n", rasters[0].Page, rasters[0].Width, rasters[0].Height)
}

// Drawing an SVG at twice its own size: the result is a PNG, opaque on white,
// which Open reads like any other file.
func ExampleProcessor_RenderSVG() {
	ctx := context.Background()
	p, err := media.NewProcessor(ctx, media.Config{RenderTypes: []string{"image/svg+xml"}})
	if err != nil {
		log.Fatal(err)
	}
	defer p.Close()

	dir, err := os.MkdirTemp("", "svg")
	if err != nil {
		log.Fatal(err)
	}
	raster, _, err := p.RenderSVG(ctx, "logo.svg", dir, media.SVGRender{DPI: 192})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("%s: %dx%d\n", filepath.Join(dir, raster.Name), raster.Width, raster.Height)
}

// The types a Processor accepts when Config.Types is nil.
func ExampleTypes() {
	for _, t := range media.Types() {
		fmt.Println(t)
	}
	// Output:
	// image/avif
	// image/bmp
	// image/g3fax
	// image/gif
	// image/heic
	// image/heif
	// image/jp2
	// image/jpeg
	// image/jxl
	// image/png
	// image/tiff
	// image/vnd.adobe.photoshop
	// image/vnd.djvu
	// image/vnd.microsoft.icon
	// image/webp
	// image/x-adobe-dng
	// image/x-exr
	// image/x-pcx
	// image/x-portable-arbitrarymap
	// image/x-portable-bitmap
	// image/x-portable-greymap
	// image/x-portable-pixmap
	// image/x-tga
	// image/x-xcf
	// video/mp2t
	// video/mp4
	// video/mpeg
	// video/quicktime
	// video/webm
	// video/x-flv
	// video/x-matroska
	// video/x-ms-asf
	// video/x-msvideo
}

// Open reads headers only, so it is also the way to ask what a file is.
func ExampleProcessor_Open() {
	ctx := context.Background()
	p, err := media.NewProcessor(ctx, media.Config{})
	if err != nil {
		log.Fatal(err)
	}
	defer p.Close()

	src, _, err := p.Open(ctx, "input", media.OpenOptions{})
	if err != nil {
		log.Fatal(err)
	}
	defer src.Close()

	info := src.Info()
	fmt.Printf("%s, %dx%d\n", info.Type, info.Width, info.Height)
	// Kind says which of Images, Animation and Video is filled in.
	switch info.Kind {
	case media.Still:
		fmt.Printf("%d image(s)\n", len(info.Images))
	case media.Animation:
		fmt.Printf("%d frames over %s\n", info.Animation.Frames, info.Animation.Duration)
	case media.Video:
		fmt.Printf("%s, %s\n", info.Video.Codec, info.Video.Duration)
	default:
		// A later version of the library may add a kind.
	}
}

// A few types cannot be told from a file's bytes (see Types): such a file is
// read only when the caller names its type.
func ExampleOpenOptions_type() {
	ctx := context.Background()
	p, err := media.NewProcessor(ctx, media.Config{})
	if err != nil {
		log.Fatal(err)
	}
	defer p.Close()

	src, _, err := p.Open(ctx, "texture.tga", media.OpenOptions{Type: "image/x-tga"})
	if err != nil {
		log.Fatal(err)
	}
	defer src.Close()
}

// One call decodes the still once and writes every Encoding from that decode.
func ExampleSource_Encode() {
	ctx := context.Background()
	p, err := media.NewProcessor(ctx, media.Config{})
	if err != nil {
		log.Fatal(err)
	}
	defer p.Close()
	src, _, err := p.Open(ctx, "photo.jpg", media.OpenOptions{})
	if err != nil {
		log.Fatal(err)
	}
	defer src.Close()

	dir, err := os.MkdirTemp("", "out") // each Encode needs an empty directory
	if err != nil {
		log.Fatal(err)
	}
	images, usage, err := src.Encode(
		ctx, dir, media.Select{},
		media.Encoding{Format: media.WebP, MaxEdge: 2048},
		media.Encoding{MaxEdge: 256, Quality: 80}, // a JPEG
	)
	if err != nil {
		log.Fatal(err)
	}
	for _, img := range images { // 000.webp, then 001.jpg
		fmt.Printf("encoding %d: %s %dx%d\n", img.Encoding, img.Name, img.Width, img.Height)
	}
	fmt.Printf("cpu %s, peak rss %d bytes\n", usage.CPU, usage.MaxRSS)
}

// Even samples a video at evenly spaced times; Image.Frames says which moment
// each file shows.
func ExampleSource_Encode_video() {
	ctx := context.Background()
	p, err := media.NewProcessor(ctx, media.Config{})
	if err != nil {
		log.Fatal(err)
	}
	defer p.Close()
	src, _, err := p.Open(ctx, "clip.mp4", media.OpenOptions{})
	if err != nil {
		log.Fatal(err)
	}
	defer src.Close()

	dir, err := os.MkdirTemp("", "samples")
	if err != nil {
		log.Fatal(err)
	}
	images, _, err := src.Encode(ctx, dir, media.Select{Frames: media.Even(8)},
		media.Encoding{Format: media.WebP, MaxEdge: 1024})
	if err != nil {
		log.Fatal(err)
	}
	// There may be fewer than 8 files: a short video has fewer frames, and a
	// sample identical to the one before it is dropped.
	for _, img := range images {
		fmt.Printf("%s shows the frame at %s\n", img.Name, img.Frames[0].Time)
	}
}

// Transcode writes the video into one WebM file, with limits that scale with its duration.
func ExampleSource_Transcode() {
	ctx := context.Background()
	p, err := media.NewProcessor(ctx, media.Config{})
	if err != nil {
		log.Fatal(err)
	}
	defer p.Close()
	src, _, err := p.Open(ctx, "clip.mov", media.OpenOptions{})
	if err != nil {
		log.Fatal(err)
	}
	defer src.Close()

	dir, err := os.MkdirTemp("", "transcode")
	if err != nil {
		log.Fatal(err)
	}
	// An encode takes far longer than any other call, so its limits scale
	// with the video's duration rather than coming from the Processor.
	limit := max(30*time.Minute, 10*src.Info().Video.Duration)
	out, usage, err := src.Transcode(ctx, dir, media.Transcode{
		Video:     media.SVTAV1{Preset: 6, CRF: 30},
		Audio:     media.Opus{Bitrate: 128_000},
		Container: media.WebM{BitExact: true},
		Limits: media.TranscodeLimits{
			WallTime: limit, CPUTime: limit.Truncate(time.Second) * time.Duration(runtime.NumCPU()),
			Threads: runtime.NumCPU(), AddressSpace: 32 << 30,
		},
	})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("%s: %d bytes in %s, %s of CPU\n", out.Name, out.Bytes, out.Wall, usage.CPU)
}

// All with Animate writes the frames of an animation into one animated WebP.
func ExampleSource_Encode_animation() {
	ctx := context.Background()
	p, err := media.NewProcessor(ctx, media.Config{})
	if err != nil {
		log.Fatal(err)
	}
	defer p.Close()
	src, _, err := p.Open(ctx, "loop.gif", media.OpenOptions{})
	if err != nil {
		log.Fatal(err)
	}
	defer src.Close()

	dir, err := os.MkdirTemp("", "preview")
	if err != nil {
		log.Fatal(err)
	}
	images, _, err := src.Encode(ctx, dir, media.Select{Frames: media.All()},
		media.Encoding{Format: media.WebP, MaxEdge: 480, Animate: true})
	if err != nil {
		log.Fatal(err)
	}
	anim := images[0] // the one file; Frames lists the source frame of each scene
	fmt.Printf("%s holds %d scenes\n", anim.Name, len(anim.Frames))
}

// KeepDecode pays for a still's decode once: an overview first, then regions
// of the full-size picture without decoding it again.
func ExampleSource_Encode_region() {
	ctx := context.Background()
	p, err := media.NewProcessor(ctx, media.Config{})
	if err != nil {
		log.Fatal(err)
	}
	defer p.Close()
	// KeepDecode may be set whatever the file is: animations and videos
	// ignore it.
	src, _, err := p.Open(ctx, "scan.tiff", media.OpenOptions{KeepDecode: true})
	if err != nil {
		log.Fatal(err)
	}
	defer src.Close()

	overview, err := os.MkdirTemp("", "overview")
	if err != nil {
		log.Fatal(err)
	}
	images, _, err := src.Encode(ctx, overview, media.Select{}, media.Encoding{MaxEdge: 1024})
	if err != nil {
		log.Fatal(err)
	}
	// Image.Region of a whole-frame output is the upright frame, known for
	// every still once it has been encoded.
	full := images[0].Region
	fmt.Printf("upright size %dx%d, %d bytes kept\n", full.Width, full.Height, src.KeptBytes())

	detail, err := os.MkdirTemp("", "detail")
	if err != nil {
		log.Fatal(err)
	}
	quarter := media.Region{X: full.Width / 2, Y: full.Height / 2, Width: full.Width / 2, Height: full.Height / 2}
	if _, _, err := src.Encode(ctx, detail, media.Select{Region: quarter}, media.Encoding{MaxEdge: 2048}); err != nil {
		log.Fatal(err)
	}
}

// A configuration for input nobody vouches for. The numbers are examples:
// choose them from what the host can bear (see the package documentation's
// Sizing section).
func ExampleNewProcessor_hostileInput() {
	ctx := context.Background()
	p, err := media.NewProcessor(ctx, media.Config{
		// Name the types. A nil list follows Types(), which a later version
		// of the library may extend.
		Types: []string{"image/jpeg", "image/png", "image/webp", "image/gif", "video/mp4"},
		Caps: media.Caps{
			MaxInputBytes:      64 << 20,    // the file on disk
			MaxFramePixels:     52_000_000,  // one decoded frame: memory per tool run; admits a 50 MP photo
			MaxAnimationFrames: 1000,        // frames an animation may declare
			MaxDecodedPixels:   900_000_000, // every frame of an animation: time to decode it
			MaxReturnedPixels:  64_000_000,  // the frames one call asks for: time and scratch
		},
		Resources: media.Resources{
			Memory:    512 << 20,        // ImageMagick's pixel cache in memory
			Map:       1 << 30,          // and memory-mapped from scratch
			Disk:      2 << 30,          // and on disk; also what a Source keeps and a video call's samples
			Threads:   2,                // per tool run
			TimeLimit: 60 * time.Second, // ImageMagick's work on one image
			// CPU of one tool run, over all its threads. The heaviest run
			// measured would need about 210 s on a slow host
			// (docs/measurements.md); a lower value ends legitimate runs.
			CPUTime: 240 * time.Second,
		},
		Dir: "/var/lib/myapp/scratch", // on disk, with room for Disk per concurrent call
	})
	if err != nil {
		log.Fatal(err)
	}
	defer p.Close()

	// The library sets no deadline on a call; the context is the wall-clock
	// bound of the Open and of every Encode it is passed to.
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	src, _, err := p.Open(ctx, "upload", media.OpenOptions{})
	if err != nil {
		log.Fatal(err)
	}
	defer src.Close()
}

// Branch on the sentinels, never on an error's text.
func Example_errors() {
	ctx := context.Background()
	p, err := media.NewProcessor(ctx, media.Config{})
	if err != nil {
		log.Fatal(err)
	}
	defer p.Close()

	src, _, err := p.Open(ctx, "upload", media.OpenOptions{})
	switch {
	case err == nil:
		defer src.Close()
	case errors.Is(err, media.ErrUnsupportedType), errors.Is(err, media.ErrTooLarge):
		// This Processor will never accept the file: reject it.
	case errors.Is(err, media.ErrInvalidRequest):
		// The call was wrong, not the file: fix the caller.
	case errors.Is(err, media.ErrInputChanged):
		// The file was replaced: open it again.
	case errors.Is(err, media.ErrTimeLimit):
		// The file cost more than Resources allow: retry later or reject.
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		// The caller's own context ended the call.
	case errors.Is(err, media.ErrClosed):
		// The Processor was closed: the program is shutting down.
	default:
		// A *ToolError, most often a file its decoder cannot read, or an
		// operating-system error. The tool's stderr is for operators' logs
		// only: it can quote the input.
		log.Printf("%v; stderr: %s", err, media.Stderr(err))
	}
}
