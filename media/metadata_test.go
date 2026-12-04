package media

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// exifJPEGHex is a JPEG of 287 bytes whose EXIF segment holds Make=TestMake,
// Model=TestModel and CreateDate=2024:01:15 12:30:45.
const exifJPEGHex = "ffd8ffe100a44578696600004d4d002a000000080004010f0002000000090000003e011000020000000a0000004802130003000000010001000087690004000000010000005200000000546573744d616b650000546573744d6f64656c000004900000070000000430323332900400020000001400000088910100070000000401020300a001000300000001ffff000000000000323032343a30313a31352031323a33303a343500ffdb004300080606070605080707070909080a0c140d0c0b0b0c1912130f141d1a1f1e1d1a1c1c20242e2720222c231c1c2837292c30313434341f27393d38323c2e333432ffc0000b08000100010101110000ffc40014000100000000000000000000000000000000ffda0008010100003f00d2cfffd9"

const minimalPNGHex = "89504e470d0a1a0a0000000d49484452000000010000000108060000001f15c4890000000d4944415478da6300010000000500010d0a2db40000000049454e44ae426082"

// referenceExiftoolArgs are the arguments the tests hold ReadMetadata to for the
// options of referenceExclude, up to and including the separator. The File and
// ExifTool groups are left out of the result by the library, not by exiftool.
var referenceExiftoolArgs = []string{"-json", "-fast2", "-G0", "--0System:all", "--1System:all", "--"}

var referenceExclude = []string{"System", "File", "ExifTool"}

func decodeHex(t testing.TB, s string) []byte {
	t.Helper()
	b := make([]byte, len(s)/2)
	for i := range b {
		if _, err := fmt.Sscanf(s[2*i:2*i+2], "%02x", &b[i]); err != nil {
			t.Fatal(err)
		}
	}
	return b
}

func readTestdata(t testing.TB, rel string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", rel))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// metadataFiles writes the files the batch tests read into a new directory,
// and returns their paths by name.
func metadataFiles(t testing.TB) map[string]string {
	t.Helper()
	dir := t.TempDir()
	junk := make([]byte, 4096)
	_, _ = rand.New(rand.NewSource(1)).Read(junk)
	files := map[string][]byte{
		"photo.jpg":  decodeHex(t, exifJPEGHex),
		"plain.png":  decodeHex(t, minimalPNGHex),
		"doc.pdf":    readTestdata(t, "pdf/base14-two-pages.pdf"),
		"clip.mp4":   readTestdata(t, "probe/clip.mp4"),
		"tone.wav":   readTestdata(t, "probe/tone.wav"),
		"notes.txt":  []byte("hello\n"),
		"junk":       junk,
		"empty":      nil,
		"exif.webp":  readTestdata(t, "orient/exif.webp"),
		"xmp.webp":   readTestdata(t, "orient/xmp.webp"),
		"cover.mp4":  readTestdata(t, "probe/cover-only.mp4"),
		"sample.rtf": readTestdata(t, "text/sample.rtf"),
	}
	paths := map[string]string{}
	for name, data := range files {
		paths[name] = filepath.Join(dir, name)
		if err := os.WriteFile(paths[name], data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return paths
}

// metadataProcessor returns a Processor over the real file, exiftool and
// ffprobe, with Config.TypeDetection and Config.Metadata set.
func metadataProcessor(t *testing.T, cfg Config) *Processor {
	t.Helper()
	requireTools(t, "file", "exiftool")
	cfg.TypeDetection, cfg.Metadata = true, true
	return requireProcessorWith(t, cfg)
}

// tagsJSON renders a result's tags as a JSON object with sorted keys.
func tagsJSON(r MetadataResult) []byte {
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, k := range slices.Sorted(maps.Keys(r.Tags)) {
		if i > 0 {
			buf.WriteByte(',')
		}
		key, _ := json.Marshal(k)
		buf.Write(key)
		buf.WriteByte(':')
		buf.Write(r.Tags[k])
	}
	buf.WriteByte('}')
	return buf.Bytes()
}

func sortedPaths(files map[string]string) []string {
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	slices.Sort(names)
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = files[n]
	}
	return out
}

func TestDetectTypeNamesTheTypes(t *testing.T) {
	p := metadataProcessor(t, Config{})
	files := metadataFiles(t)
	want := map[string]string{
		"photo.jpg": "image/jpeg", "plain.png": "image/png", "doc.pdf": "application/pdf", "clip.mp4": "video/mp4",
		"notes.txt": "text/plain", "empty": "inode/x-empty", "junk": "application/octet-stream", "sample.rtf": "text/rtf",
	}
	var names, paths []string
	for n := range want {
		names, paths = append(names, n), append(paths, files[n])
	}
	got, usage, err := p.DetectType(context.Background(), paths, TypeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for i, n := range names {
		if got[i].Err != nil || got[i].Type != want[n] {
			t.Errorf("%s: %+v, want %s", n, got[i], want[n])
		}
	}
	if usage.CPU <= 0 || usage.MaxRSS <= 0 {
		t.Errorf("usage = %+v, want the tool's", usage)
	}
}

// What a batch answers for a file is what the call answers for it alone, and a
// file that cannot be read fails only itself.
func TestBatchAnswersEqualSingleAnswers(t *testing.T) {
	p := metadataProcessor(t, Config{})
	files := metadataFiles(t)
	paths := sortedPaths(files)
	paths = append(paths, filepath.Join(t.TempDir(), "missing"), t.TempDir())
	ctx := context.Background()

	batchTypes, _, err := p.DetectType(ctx, paths, TypeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, typeOpt := range []bool{false, true} {
		opts := MetadataOptions{Fast: 2, Exclude: referenceExclude, Type: typeOpt}
		batchMeta, _, err := p.ReadMetadata(ctx, paths, opts)
		if err != nil {
			t.Fatal(err)
		}
		for i, path := range paths {
			one, _, err := p.ReadMetadata(ctx, []string{path}, opts)
			if err != nil {
				t.Fatal(err)
			}
			if got, want := batchMeta[i], one[0]; !reflect.DeepEqual(got.Tags, want.Tags) || got.MIMEType != want.MIMEType || errText(got.Err) != errText(want.Err) {
				t.Errorf("metadata of %s (Type %v) in a batch %+v, alone %+v", filepath.Base(path), typeOpt, got, want)
			}
		}
		for i, r := range batchMeta[len(batchMeta)-2:] {
			if r.Err == nil {
				t.Errorf("metadata of unreadable input %d has no error", i)
			}
		}
	}
	for i, path := range paths {
		one, _, err := p.DetectType(ctx, []string{path}, TypeOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if batchTypes[i].Type != one[0].Type || errText(batchTypes[i].Err) != errText(one[0].Err) {
			t.Errorf("type of %s in a batch %+v, alone %+v", filepath.Base(path), batchTypes[i], one[0])
		}
	}
}

func TestReadMetadataReadsTags(t *testing.T) {
	p := metadataProcessor(t, Config{})
	files := metadataFiles(t)
	got, _, err := p.ReadMetadata(context.Background(), []string{files["photo.jpg"], files["plain.png"], files["junk"], files["doc.pdf"]},
		MetadataOptions{Fast: 2, Exclude: referenceExclude})
	if err != nil {
		t.Fatal(err)
	}
	if string(got[0].Tags["EXIF:Make"]) != `"TestMake"` || string(got[0].Tags["EXIF:Model"]) != `"TestModel"` {
		t.Errorf("tags of the photo = %s", tagsJSON(got[0]))
	}
	for k := range got[0].Tags {
		if strings.HasPrefix(k, "File:") || strings.HasPrefix(k, "System:") || strings.HasPrefix(k, "ExifTool:") {
			t.Errorf("tag %s is of an excluded group", k)
		}
	}
	if !errors.Is(got[2].Err, ErrUnsupportedType) || len(got[2].Tags) != 0 {
		t.Errorf("junk: %+v, want exiftool's error", got[2])
	}
	if _, ok := got[3].Tags["PDF:PDFVersion"]; !ok {
		t.Errorf("tags of the PDF = %s", tagsJSON(got[3]))
	}
}

// MIMEType is exiftool's own, which tells a camera raw file from the TIFF
// libmagic calls it, and asking for it leaves the tags as they were.
func TestReadMetadataTypeLeavesTheTagsAsTheyWere(t *testing.T) {
	p := metadataProcessor(t, Config{})
	files := metadataFiles(t)
	paths := sortedPaths(files)
	for _, exclude := range [][]string{referenceExclude, {"System", "ExifTool"}, nil} {
		without, _, err := p.ReadMetadata(context.Background(), paths, MetadataOptions{Fast: 2, Exclude: exclude})
		if err != nil {
			t.Fatal(err)
		}
		with, _, err := p.ReadMetadata(context.Background(), paths, MetadataOptions{Fast: 2, Exclude: exclude, Type: true})
		if err != nil {
			t.Fatal(err)
		}
		for i := range paths {
			if !reflect.DeepEqual(with[i].Tags, without[i].Tags) || errText(with[i].Err) != errText(without[i].Err) {
				t.Errorf("exclude %v, %s: tags differ with Type:\n with    %s\n without %s", exclude, filepath.Base(paths[i]), tagsJSON(with[i]), tagsJSON(without[i]))
			}
		}
	}
	got, _, err := p.ReadMetadata(context.Background(), []string{files["photo.jpg"], files["doc.pdf"], files["clip.mp4"], files["junk"]}, MetadataOptions{Exclude: referenceExclude, Type: true})
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{"image/jpeg", "application/pdf", "video/mp4", ""} {
		if got[i].MIMEType != want {
			t.Errorf("MIMEType %d = %q, want %q", i, got[i].MIMEType, want)
		}
	}
}

// A TIFF that carries a DNG version is image/tiff to libmagic and a DNG to
// exiftool, which is how a camera raw file is told from a TIFF.
func TestReadMetadataTypeNamesWhatLibmagicCallsTIFF(t *testing.T) {
	p := metadataProcessor(t, Config{})
	dng, plain := filepath.Join("testdata", "probe", "dng-tagged.tif"), filepath.Join("testdata", "probe", "plain.tif")
	types, _, err := p.DetectType(context.Background(), []string{dng, plain}, TypeOptions{})
	if err != nil || types[0].Type != "image/tiff" || types[1].Type != "image/tiff" {
		t.Fatalf("types = %+v, %v, want image/tiff for both", types, err)
	}
	meta, _, err := p.ReadMetadata(context.Background(), []string{dng, plain}, MetadataOptions{Exclude: referenceExclude, Type: true})
	if err != nil {
		t.Fatal(err)
	}
	if meta[0].MIMEType != "image/x-adobe-dng" || meta[1].MIMEType != "image/tiff" {
		t.Errorf("MIMEType = %q and %q, want image/x-adobe-dng and image/tiff", meta[0].MIMEType, meta[1].MIMEType)
	}
}

func TestProbeStreamsDescribesTheStreams(t *testing.T) {
	p := metadataProcessor(t, Config{})
	got, usage, err := p.ProbeStreams(context.Background(), filepath.Join("testdata", "probe", "clip.mp4"), ProbeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	want := Streams{Format: "mov,mp4,m4a,3gp,3g2,mj2", Duration: time.Second, Streams: []Stream{{
		Index: 0, Kind: "video", Codec: "h264", Tag: "avc1", Width: 64, Height: 48, Frames: 5,
		Duration: time.Second, AvgFrameRate: Rate{5, 1}, RFrameRate: Rate{5, 1},
	}}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("streams = %+v, want %+v", got, want)
	}
	if usage.CPU <= 0 {
		t.Errorf("usage = %+v", usage)
	}
	cover, _, err := p.ProbeStreams(context.Background(), filepath.Join("testdata", "probe", "cover-only.mp4"), ProbeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, s := range cover.Streams {
		kinds = append(kinds, fmt.Sprintf("%s/%v", s.Kind, s.AttachedPic))
	}
	if !slices.Equal(kinds, []string{"audio/false", "video/true"}) {
		t.Errorf("streams = %v, want an audio stream and an attached picture", kinds)
	}
}

// A container outside the demuxers the probe may use is refused, and named in
// Formats it is read; a file that is no media at all is refused too.
func TestProbeStreamsReadsOnlyTheDemuxersItIsGiven(t *testing.T) {
	p := metadataProcessor(t, Config{})
	files := metadataFiles(t)
	ctx := context.Background()
	if _, _, err := p.ProbeStreams(ctx, files["tone.wav"], ProbeOptions{}); !errors.Is(err, ErrUnsupportedType) {
		t.Errorf("a WAV by default: err = %v, want ErrUnsupportedType", err)
	}
	got, _, err := p.ProbeStreams(ctx, files["tone.wav"], ProbeOptions{Formats: []string{"wav"}})
	if err != nil || len(got.Streams) != 1 || got.Streams[0].Kind != "audio" {
		t.Errorf("a WAV named in Formats: %+v, %v", got, err)
	}
	for _, name := range []string{"notes.txt", "junk", "empty", "photo.jpg"} {
		if _, _, err := p.ProbeStreams(ctx, files[name], ProbeOptions{}); !errors.Is(err, ErrUnsupportedType) {
			t.Errorf("%s: err = %v, want ErrUnsupportedType", name, err)
		}
	}
	if _, _, err := p.ProbeStreams(ctx, files["clip.mp4"], ProbeOptions{WallTime: -1}); !errors.Is(err, ErrInvalidRequest) || !strings.Contains(err.Error(), "WallTime") || strings.Contains(err.Error(), "Limits") {
		t.Errorf("a negative WallTime: err = %v", err)
	}
	truncated := writeFile(t, "truncated.mp4", readTestdata(t, "probe/clip.mp4")[:3000])
	if _, _, err := p.ProbeStreams(ctx, truncated, ProbeOptions{}); !errors.Is(err, ErrMalformed) || errors.Is(err, ErrUnsupportedType) {
		t.Errorf("a truncated MP4: err = %v, want ErrMalformed", err)
	}
	for _, bad := range [][]string{{}, {"Mov"}, {"mov,asf"}, {"mov;x"}} {
		if _, _, err := p.ProbeStreams(ctx, files["clip.mp4"], ProbeOptions{Formats: bad}); !errors.Is(err, ErrInvalidRequest) {
			t.Errorf("Formats %q: err = %v, want ErrInvalidRequest", bad, err)
		}
	}
}

// A concat list is a file that names other inputs, and the demuxer that reads
// it is among those the probe may be given. What it names is not read: not
// another file, and not a URL, whatever the sandbox does.
func TestProbeStreamsDoesNotFollowWhatAFileNames(t *testing.T) {
	other := filepath.Join(t.TempDir(), "other.mp4")
	if err := os.WriteFile(other, readTestdata(t, "probe/clip.mp4"), 0o600); err != nil {
		t.Fatal(err)
	}
	list := func(target string) string {
		return writeFile(t, "list", []byte("ffconcat version 1.0\nfile '"+target+"'\n"))
	}
	concat := ProbeOptions{Formats: []string{"concat", "mov"}}
	ctx := context.Background()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	var connected atomic.Bool
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			connected.Store(true)
			_ = c.Close()
		}
	}()
	for _, unsandboxed := range []bool{false, true} {
		p := metadataProcessor(t, Config{Unsandboxed: unsandboxed})
		for name, target := range map[string]string{"file": other, "url": "http://" + ln.Addr().String() + "/x.mp4"} {
			got, _, err := p.ProbeStreams(ctx, list(target), concat)
			if err == nil && len(got.Streams) > 0 {
				t.Errorf("unsandboxed %v: the probe read what the list names (%s): %+v", unsandboxed, name, got)
			}
		}
	}
	time.Sleep(100 * time.Millisecond)
	if connected.Load() {
		t.Error("the probe opened a connection to a URL the file names")
	}
}

// A DjVu annotation of the CVE-2021-22204 kind is data to exiftool, never code,
// with or without the sandbox.
func TestReadMetadataDoesNotRunADjVuAnnotation(t *testing.T) {
	for _, unsandboxed := range []bool{false, true} {
		t.Run(fmt.Sprintf("unsandboxed=%v", unsandboxed), func(t *testing.T) {
			p := metadataProcessor(t, Config{Unsandboxed: unsandboxed})
			marker := filepath.Join(t.TempDir(), "executed")
			payload := []byte("(metadata (Copyright \"\\\n\" . qx{touch " + marker + "} . \\\" b \"))")
			chunk := append(binary.BigEndian.AppendUint32([]byte("ANTa"), uint32(len(payload))), payload...)
			if len(payload)%2 == 1 {
				chunk = append(chunk, 0)
			}
			body := append([]byte("DJVU"), chunk...)
			file := append(binary.BigEndian.AppendUint32([]byte("AT&TFORM"), uint32(len(body))), body...)
			got, _, err := p.ReadMetadata(context.Background(), []string{writeFile(t, "evil", file)}, MetadataOptions{Fast: 2, Exclude: referenceExclude})
			if err != nil || got[0].Err != nil {
				t.Fatalf("%v, %+v", err, got)
			}
			if _, ok := got[0].Tags["DjVu:Copyright"]; !ok {
				t.Errorf("tags = %s, want the annotation read as data", tagsJSON(got[0]))
			}
			if _, err := os.Stat(marker); err == nil {
				t.Fatal("exiftool ran the annotation")
			}
		})
	}
}

// failingRunner makes the tool's run fail as a hostile file would make it,
// for a run that has an input holding the marker, and counts the runs.
type failingRunner struct {
	marker string
	mode   string // "crash" or "hang"
	runs   atomic.Int32
	mu     sync.Mutex
	sizes  []int
}

func (f *failingRunner) wrap(next runner) runner {
	return func(ctx context.Context, spec runSpec, stdout, stderr io.Writer) (toolResult, error) {
		if name := filepath.Base(spec.Tool); name != "file" && name != "exiftool" {
			return next(ctx, spec, stdout, stderr)
		}
		f.runs.Add(1)
		f.mu.Lock()
		f.sizes = append(f.sizes, len(spec.Inputs))
		f.mu.Unlock()
		for _, in := range spec.Inputs {
			head := make([]byte, len(f.marker))
			if _, err := in.ReadAt(head, 0); err == nil && string(head) == f.marker {
				if f.mode == "hang" {
					<-ctx.Done()
					return toolResult{}, ctx.Err()
				}
				return toolResult{Signal: int(syscall.SIGSEGV)}, nil
			}
		}
		return next(ctx, spec, stdout, stderr)
	}
}

func hostileProcessor(t *testing.T, f *failingRunner, cfg Config) *Processor {
	t.Helper()
	requireTools(t, "file", "exiftool", "magick", "ffmpeg", "ffprobe")
	cfg.TypeDetection, cfg.Metadata = true, true
	p, err := newProcessor(context.Background(), cfg, f.wrap)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close() })
	return p
}

// A run that fails because of one file is run again file by file, so only
// that file loses its answer.
func TestABatchRunThatFailsIsRunAgainOneFileAtATime(t *testing.T) {
	files := metadataFiles(t)
	boom := writeFile(t, "boom", []byte("BOOM and more"))
	paths := []string{files["photo.jpg"], boom, files["doc.pdf"], files["notes.txt"]}
	for _, mode := range []string{"crash", "hang"} {
		t.Run(mode, func(t *testing.T) {
			f := &failingRunner{marker: "BOOM", mode: mode}
			p := hostileProcessor(t, f, Config{})
			limits := BatchLimits{}
			if mode == "hang" {
				limits.WallTime = time.Second
			}
			types, _, err := p.DetectType(context.Background(), paths, TypeOptions{Limits: limits})
			if err != nil {
				t.Fatal(err)
			}
			meta, _, err := p.ReadMetadata(context.Background(), paths, MetadataOptions{Fast: 2, Exclude: referenceExclude, Limits: limits})
			if err != nil {
				t.Fatal(err)
			}
			for i, want := range []string{"image/jpeg", "", "application/pdf", "text/plain"} {
				if i == 1 {
					var te *ToolError
					switch mode {
					case "crash":
						if !errors.As(types[i].Err, &te) || te.Signal != syscall.SIGSEGV || !errors.As(meta[i].Err, &te) {
							t.Errorf("the hostile file: %v and %v, want a *ToolError killed by SIGSEGV", types[i].Err, meta[i].Err)
						}
					default:
						if !errors.Is(types[i].Err, ErrTimeLimit) || !errors.Is(meta[i].Err, ErrTimeLimit) {
							t.Errorf("the hostile file: %v and %v, want ErrTimeLimit", types[i].Err, meta[i].Err)
						}
					}
					continue
				}
				if types[i].Err != nil || types[i].Type != want {
					t.Errorf("type %d = %+v, want %s", i, types[i], want)
				}
				if meta[i].Err != nil || len(meta[i].Tags) == 0 && i != 3 {
					t.Errorf("metadata %d = %+v", i, meta[i])
				}
			}
			// Per call: the batch, then each of the four files alone.
			f.mu.Lock()
			defer f.mu.Unlock()
			if want := []int{4, 1, 1, 1, 1, 4, 1, 1, 1, 1}; !slices.Equal(f.sizes, want) {
				t.Errorf("runs of %v inputs, want %v", f.sizes, want)
			}
		})
	}
}

// A run that gives every file an answer is not run again.
func TestABatchRunThatSucceedsRunsOnce(t *testing.T) {
	f := &failingRunner{marker: "BOOM"}
	p := hostileProcessor(t, f, Config{})
	files := metadataFiles(t)
	paths := sortedPaths(files)
	if _, _, err := p.DetectType(context.Background(), paths, TypeOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.ReadMetadata(context.Background(), paths, MetadataOptions{Fast: 2}); err != nil {
		t.Fatal(err)
	}
	if n := f.runs.Load(); n != 2 {
		t.Errorf("%d runs for two calls", n)
	}
}

func TestBatchCallsRefuseWhatTheirLimitsForbid(t *testing.T) {
	p := metadataProcessor(t, Config{})
	files := metadataFiles(t)
	paths := []string{files["photo.jpg"], files["doc.pdf"], files["notes.txt"]}
	ctx := context.Background()
	size := func(n string) int64 {
		info, err := os.Stat(files[n])
		if err != nil {
			t.Fatal(err)
		}
		return info.Size()
	}
	for name, c := range map[string]struct {
		paths  []string
		limits BatchLimits
		want   error
	}{
		"no input":        {nil, BatchLimits{}, ErrInvalidRequest},
		"too many":        {paths, BatchLimits{MaxInputs: 2}, ErrInvalidRequest},
		"above ceiling":   {paths, BatchLimits{MaxInputs: 257}, ErrInvalidRequest},
		"negative inputs": {paths, BatchLimits{MaxInputs: -1}, ErrInvalidRequest},
		"negative bytes":  {paths, BatchLimits{MaxBytes: -1}, ErrInvalidRequest},
		"negative wall":   {paths, BatchLimits{WallTime: -1}, ErrInvalidRequest},
		"bytes in all":    {paths, BatchLimits{MaxBytes: size("photo.jpg") + size("doc.pdf")}, ErrTooLarge},
		"one file":        {paths[1:2], BatchLimits{MaxBytes: size("doc.pdf") - 1}, ErrTooLarge},
	} {
		if _, _, err := p.DetectType(ctx, c.paths, TypeOptions{Limits: c.limits}); !errors.Is(err, c.want) {
			t.Errorf("DetectType, %s: err = %v, want %v", name, err, c.want)
		}
		if _, _, err := p.ReadMetadata(ctx, c.paths, MetadataOptions{Limits: c.limits}); !errors.Is(err, c.want) {
			t.Errorf("ReadMetadata, %s: err = %v, want %v", name, err, c.want)
		}
	}
	if _, _, err := p.DetectType(ctx, paths, TypeOptions{Limits: BatchLimits{MaxInputs: 3, MaxBytes: size("photo.jpg") + size("doc.pdf") + size("notes.txt")}}); err != nil {
		t.Errorf("a batch at its limits: %v", err)
	}
	// The per-file cap of Config.Caps is the decoders'; typing a file reads it where it is.
	small := metadataProcessor(t, Config{Caps: Caps{MaxInputBytes: 10}})
	if got, _, err := small.DetectType(ctx, paths[1:2], TypeOptions{}); err != nil || got[0].Err != nil {
		t.Errorf("a file over Caps.MaxInputBytes: %+v, %v", got, err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := p.DetectType(cancelled, paths, TypeOptions{}); !errors.Is(err, context.Canceled) {
		t.Errorf("a cancelled context: err = %v", err)
	}
	if _, _, err := p.ReadMetadata(ctx, paths, MetadataOptions{Fast: 3}); !errors.Is(err, ErrInvalidRequest) {
		t.Errorf("Fast 3: err = %v", err)
	}
	for _, g := range []string{"File:all", "", "a b", "--x"} {
		if _, _, err := p.ReadMetadata(ctx, paths, MetadataOptions{Exclude: []string{g}}); !errors.Is(err, ErrInvalidRequest) {
			t.Errorf("Exclude %q: err = %v", g, err)
		}
	}
	_ = p.Close()
	if _, _, err := p.DetectType(ctx, paths, TypeOptions{}); !errors.Is(err, ErrClosed) {
		t.Errorf("a closed Processor: err = %v", err)
	}
}

func TestBatchCallsNeedTheirConfig(t *testing.T) {
	p := stubProcessor(t, Config{})
	ctx := context.Background()
	if _, _, err := p.DetectType(ctx, []string{"x"}, TypeOptions{}); !errors.Is(err, ErrInvalidRequest) {
		t.Errorf("DetectType without Config.TypeDetection: err = %v", err)
	}
	if _, _, err := p.ReadMetadata(ctx, []string{"x"}, MetadataOptions{}); !errors.Is(err, ErrInvalidRequest) {
		t.Errorf("ReadMetadata without Config.Metadata: err = %v", err)
	}
	d, err := deriveProcessor(Config{})
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(d.toolNames, "file") || slices.Contains(d.toolNames, "exiftool") {
		t.Errorf("tools %v of the zero Config include file or exiftool", d.toolNames)
	}
	if d, _ := deriveProcessor(Config{TypeDetection: true, Metadata: true}); !slices.Contains(d.toolNames, "file") || !slices.Contains(d.toolNames, "exiftool") || !d.confines {
		t.Errorf("tools %v of the batch Config", d.toolNames)
	}
}

func TestScaledSecondsGrowsWithTheInputs(t *testing.T) {
	for _, c := range []struct {
		base uint64
		n    int
		want uint64
	}{{300, 1, 300}, {300, 2, 301}, {300, 32, 331}, {1, 11, 11}, {5, 3, 7}, {1 << 62, 256, uint64(1<<63-1) / 1e9}} {
		if got := scaledSeconds(c.base, c.n); got != c.want {
			t.Errorf("scaledSeconds(%d, %d) = %d, want %d", c.base, c.n, got, c.want)
		}
	}
}

// Parsing: what exiftool's output becomes.

func TestParseExiftoolDropsBinaryPlaceholdersAndNulls(t *testing.T) {
	out, err := parseExiftool([]byte(`[{"SourceFile":"/dev/fd/3","EXIF:Make":"ACME","EXIF:Thumb":"(Binary data 1234 bytes, use -b option to extract)","EXIF:Empty":null,"EXIF:Num":3,"XMP:Text":"(Binary data is text)"}]`), []string{"/dev/fd/3"}, false, false)
	if err != nil {
		t.Fatal(err)
	}
	got := out[0].answer
	if string(tagsJSON(got)) != `{"EXIF:Make":"ACME","EXIF:Num":3,"XMP:Text":"(Binary data is text)"}` {
		t.Errorf("tags = %s", tagsJSON(got))
	}
}

func TestParseExiftoolKeepsAnEmptyTagSet(t *testing.T) {
	out, err := parseExiftool([]byte(`[{"SourceFile":"/dev/fd/3"}]`), []string{"/dev/fd/3"}, false, false)
	if err != nil || out[0] == nil || out[0].err != nil {
		t.Fatalf("%+v, %v", out, err)
	}
	if got := out[0].answer; got.Tags == nil || len(got.Tags) != 0 || string(tagsJSON(got)) != "{}" {
		t.Errorf("tags = %#v, JSON %s, want an empty set", got.Tags, tagsJSON(got))
	}
}

func TestParseExiftoolSeparatesAFileErrorFromMissingAndBadOutput(t *testing.T) {
	refs := []string{"/dev/fd/3", "/dev/fd/4", "/dev/fd/5"}
	out, err := parseExiftool([]byte(`[{"SourceFile":"/dev/fd/4","ExifTool:Error":"Error reading binary PLIST file"},{"SourceFile":"/dev/fd/5","A:b":1}]`), refs, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if out[0] != nil {
		t.Errorf("a file with no entry has an outcome: %+v", out[0])
	}
	if !errors.Is(out[1].err, ErrMalformed) || !strings.Contains(out[1].err.Error(), "Error reading binary PLIST file") {
		t.Errorf("a file exiftool rejected: err = %v, want ErrMalformed with its message", out[1].err)
	}
	if out[2].err != nil || string(tagsJSON(out[2].answer)) != `{"A:b":1}` {
		t.Errorf("an entry = %+v", out[2])
	}
	for _, bad := range []string{"not json", ``, `{"SourceFile":"x"}`, `[{"Make":"x"}]`} {
		if _, err := parseExiftool([]byte(bad), refs, false, false); err == nil {
			t.Errorf("output %q parsed", bad)
		}
	}
}

func TestParseExiftoolReadsTheTypeAndDropsTheFileGroup(t *testing.T) {
	entry := []byte(`[{"SourceFile":"/dev/fd/3","File:MIMEType":"image/x-nikon-nef","File:FileSize":"1 kB","EXIF:Make":"N"}]`)
	for _, c := range []struct {
		dropFile bool
		want     string
	}{{true, `{"EXIF:Make":"N"}`}, {false, `{"EXIF:Make":"N","File:FileSize":"1 kB","File:MIMEType":"image/x-nikon-nef"}`}} {
		out, err := parseExiftool(entry, []string{"/dev/fd/3"}, true, c.dropFile)
		if err != nil {
			t.Fatal(err)
		}
		if got := out[0].answer; got.MIMEType != "image/x-nikon-nef" || string(tagsJSON(got)) != c.want {
			t.Errorf("dropFile %v: %q, %s", c.dropFile, got.MIMEType, tagsJSON(got))
		}
	}
}

func TestTypeToolReadsLinesAndRefusesAnswerlessOnes(t *testing.T) {
	out, err := typeTool.parse([]byte("image/jpeg\ncannot open `/dev/fd/4' (Permission denied)\ninode/x-empty\n"), []string{"a", "b", "c"})
	if err != nil {
		t.Fatal(err)
	}
	if out[0].answer != "image/jpeg" || out[2].answer != "inode/x-empty" || out[0].err != nil {
		t.Errorf("outcomes = %+v %+v", out[0], out[2])
	}
	if out[1].err == nil || out[1].answer != "" {
		t.Errorf("a line with no type: %+v", out[1])
	}
	if _, err := typeTool.parse([]byte("image/jpeg\n"), []string{"a", "b"}); err == nil {
		t.Error("fewer lines than inputs parsed")
	}
}

func TestParseStreamsKeepsWhatTheSelectionRulesNeed(t *testing.T) {
	got, err := parseStreams([]byte(`{
		"streams":[
			{"index":0,"codec_type":"video","codec_name":"mjpeg","codec_tag_string":"[0][0][0][0]","width":720,"height":480,"avg_frame_rate":"0/0","r_frame_rate":"90000/1","duration":"212.052000","disposition":{"attached_pic":1}},
			{"index":2,"codec_type":"video","codec_name":"wmv3","width":720,"height":480,"nb_frames":"6361","avg_frame_rate":"30000/1001","r_frame_rate":"30000/1001","duration":"212.052000","disposition":{"attached_pic":0}},
			{"index":1,"codec_type":"video","codec_name":"none","codec_tag_string":"drmi","width":0,"height":0,"avg_frame_rate":"24/1","duration":"N/A"},
			{"index":3,"codec_type":"data","codec_name":"none","codec_tag_string":"mebx"}
		],
		"format":{"format_name":"asf","duration":"212.052000"}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	if got.Format != "asf" || got.Duration != 212052*time.Millisecond || len(got.Streams) != 4 {
		t.Fatalf("streams = %+v", got)
	}
	pic, wmv, drm, data := got.Streams[0], got.Streams[1], got.Streams[2], got.Streams[3]
	if !pic.AttachedPic || pic.AvgFrameRate != (Rate{}) || pic.RFrameRate != (Rate{90000, 1}) || pic.RFrameRate.String() != "90000/1" || pic.AvgFrameRate.String() != "0/0" {
		t.Errorf("attached picture = %+v", pic)
	}
	if wmv.Index != 2 || wmv.Codec != "wmv3" || wmv.Frames != 6361 || wmv.AttachedPic || wmv.AvgFrameRate.String() != "30000/1001" {
		t.Errorf("video = %+v", wmv)
	}
	if drm.Tag != "drmi" || drm.Width != 0 || drm.Height != 0 || drm.Duration != 0 {
		t.Errorf("DRM stream = %+v", drm)
	}
	if data.Kind != "data" || data.Codec != "none" || data.Tag != "mebx" {
		t.Errorf("data stream = %+v", data)
	}
	if _, err := parseStreams([]byte("{")); err == nil {
		t.Error("invalid JSON parsed")
	}
}

// Golden argument lists.

// Each call gives its tool the arguments recorded in its golden file: the usual
// ones for the tool, the descriptors of the inputs in place of their paths, and
// -L for file.
func TestMetadataCallsArgv(t *testing.T) {
	pdf := filepath.Join("testdata", "pdf", "base14-two-pages.pdf")
	jpg := writeFile(t, "photo.jpg", decodeHex(t, exifJPEGHex))
	clip := filepath.Join("testdata", "probe", "clip.mp4")
	cfg := Config{TypeDetection: true, Metadata: true}
	call := func(t *testing.T, name string, do func(p *Processor) error) {
		p, _, g := goldenProcessor(t, name, cfg)
		if err := do(p); err != nil {
			t.Fatal(err)
		}
		var calls [][]string
		for _, s := range g.steps {
			calls = append(calls, append([]string{s.Tool}, s.Argv...))
		}
		checkGolden(t, name, goldenArgv(calls, "/nonexistent-out"))
	}
	ctx := context.Background()
	t.Run("metadata-type", func(t *testing.T) {
		call(t, "metadata-type", func(p *Processor) error {
			got, _, err := p.DetectType(ctx, []string{jpg, pdf}, TypeOptions{})
			if err == nil && (got[0].Type != "image/jpeg" || got[1].Type != "application/pdf") {
				err = fmt.Errorf("types = %+v", got)
			}
			return err
		})
	})
	t.Run("metadata-exiftool", func(t *testing.T) {
		call(t, "metadata-exiftool", func(p *Processor) error {
			_, _, err := p.ReadMetadata(ctx, []string{jpg, pdf}, MetadataOptions{Fast: 2, Exclude: referenceExclude})
			return err
		})
	})
	t.Run("metadata-exiftool-type", func(t *testing.T) {
		call(t, "metadata-exiftool-type", func(p *Processor) error {
			_, _, err := p.ReadMetadata(ctx, []string{jpg}, MetadataOptions{Fast: 2, Exclude: referenceExclude, Type: true})
			return err
		})
	})
	t.Run("metadata-probe", func(t *testing.T) {
		call(t, "metadata-probe", func(p *Processor) error {
			_, _, err := p.ProbeStreams(ctx, clip, ProbeOptions{})
			return err
		})
	})
}

// ReadMetadata's arguments for the usual options are the reference list, then
// the descriptors of the files.
func TestExiftoolArgvEqualsTheReference(t *testing.T) {
	tool, err := metadataTool(MetadataOptions{Fast: 2, Exclude: referenceExclude})
	if err != nil {
		t.Fatal(err)
	}
	want := append(slices.Clone(referenceExiftoolArgs), "/dev/fd/3", "/dev/fd/4")
	if got := tool.args([]string{"/dev/fd/3", "/dev/fd/4"}); !slices.Equal(got, want) {
		t.Errorf("args = %q, want %q", got, want)
	}
	if got, want := typeTool.args([]string{"/dev/fd/3"}), []string{"--mime-type", "--brief", "-L", "--", "/dev/fd/3"}; !slices.Equal(got, want) {
		t.Errorf("file args = %q, want %q", got, want)
	}
	withType, _ := metadataTool(MetadataOptions{Fast: 2, Exclude: referenceExclude, Type: true})
	if got := withType.args([]string{"/dev/fd/3"}); slices.Contains(got, "--File:all") || slices.Contains(got, "--ExifTool:all") || !slices.Contains(got, "--0System:all") {
		t.Errorf("args with Type = %q, want the File and ExifTool groups left to the parser", got)
	}
}

// Review regression tests.

// exiftool under -G0 names its per-file error "ExifTool:Error", and
// --ExifTool:all removes it from the output. A file exiftool cannot read has
// an error, whichever groups are excluded, and the error is never a tag.
func TestReadMetadataReportsAFileExiftoolCannotRead(t *testing.T) {
	p := metadataProcessor(t, Config{})
	files := metadataFiles(t)
	for _, exclude := range [][]string{referenceExclude, nil} {
		got, _, err := p.ReadMetadata(context.Background(), []string{files["junk"], files["empty"]}, MetadataOptions{Fast: 2, Exclude: exclude})
		if err != nil {
			t.Fatal(err)
		}
		for i, name := range []string{"junk", "empty"} {
			if !errors.Is(got[i].Err, ErrUnsupportedType) {
				t.Errorf("exclude %v, %s: err = %v, tags %s; want exiftool's error", exclude, name, got[i].Err, tagsJSON(got[i]))
			}
			if _, ok := got[i].Tags["ExifTool:Error"]; ok {
				t.Errorf("exclude %v, %s: exiftool's error is a tag", exclude, name)
			}
		}
	}
}

// The entry real exiftool prints for a file it rejects under -G0.
func TestParseExiftoolReadsTheGroupedError(t *testing.T) {
	out, err := parseExiftool([]byte(`[{"SourceFile":"/dev/fd/3","ExifTool:ExifToolVersion":13.59,"ExifTool:Error":"Unknown file type"}]`), []string{"/dev/fd/3"}, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if !errors.Is(out[0].err, ErrUnsupportedType) || !strings.Contains(out[0].err.Error(), "Unknown file type") {
		t.Errorf("err = %v, tags %s; want ErrUnsupportedType with exiftool's message", out[0].err, tagsJSON(out[0].answer))
	}
	out, err = parseExiftool([]byte(`[{"SourceFile":"/dev/fd/3","ExifTool:Error":"Error reading binary PLIST file","ExifTool:Warning":"w"}]`), []string{"/dev/fd/3"}, false, false)
	if err != nil || !errors.Is(out[0].err, ErrMalformed) || errors.Is(out[0].err, ErrUnsupportedType) {
		t.Errorf("another error: %v, %v; want ErrMalformed", out, err)
	}
}

// Without the File and System groups excluded, exiftool reports the name it
// was given: the descriptor, whose number is the file's position in the run.
// An answer must not depend on that position.
func TestBatchAnswersEqualSingleAnswersWithoutExclusions(t *testing.T) {
	p := metadataProcessor(t, Config{})
	files := metadataFiles(t)
	paths := []string{files["plain.png"], files["photo.jpg"]}
	batch, _, err := p.ReadMetadata(context.Background(), paths, MetadataOptions{Fast: 2})
	if err != nil {
		t.Fatal(err)
	}
	one, _, err := p.ReadMetadata(context.Background(), paths[1:], MetadataOptions{Fast: 2})
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"File:FileName", "File:Directory"} {
		if b, s := string(batch[1].Tags[k]), string(one[0].Tags[k]); b != s {
			t.Errorf("%s in a batch %s, alone %s", k, b, s)
		}
	}
}

// The cap on a run's output grows with the files in it, so a file whose
// answer is larger than a single run may print has one in a batch and an
// ErrTooLarge alone.
func TestBatchOutputCapDoesNotDependOnTheBatch(t *testing.T) {
	big := strings.Repeat("x", batchOutputBase+batchOutputPerInput+batchOutputPerInput/2)
	p := argvProcessor(t, Config{Metadata: true}, func(_ context.Context, spec runSpec, stdout, _ io.Writer) (toolResult, error) {
		refs := spec.Args[slices.Index(spec.Args, "--")+1:]
		var entries []string
		for i, in := range spec.Inputs {
			head := make([]byte, 1)
			_, _ = in.ReadAt(head, 0)
			value := "small"
			if head[0] == 'B' {
				value = big
			}
			entries = append(entries, fmt.Sprintf(`{"SourceFile":%q,"XMP:Note":%q}`, refs[i], value))
		}
		_, err := io.WriteString(stdout, "["+strings.Join(entries, ",")+"]")
		if err != nil {
			return toolResult{Signal: int(syscall.SIGPIPE)}, nil
		}
		return toolResult{}, nil
	})
	bigFile, smallFile := writeFile(t, "big", []byte("B")), writeFile(t, "small", []byte("s"))
	batch, _, err := p.ReadMetadata(context.Background(), []string{bigFile, smallFile}, MetadataOptions{})
	if err != nil {
		t.Fatal(err)
	}
	one, _, err := p.ReadMetadata(context.Background(), []string{bigFile}, MetadataOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if errText(batch[0].Err) != errText(one[0].Err) || len(batch[0].Tags) != len(one[0].Tags) {
		t.Errorf("a large answer in a batch: %d tags, err %v; alone: %d tags, err %v", len(batch[0].Tags), batch[0].Err, len(one[0].Tags), one[0].Err)
	}
}

// libmagic's database gives GRIB files a type with a parameter, which file
// prints as it is.
func TestTypeToolKeepsATypeWithAParameter(t *testing.T) {
	out, err := typeTool.parse([]byte("application/grib;edition=2\n"), []string{"a"})
	if err != nil {
		t.Fatal(err)
	}
	if out[0].err != nil || out[0].answer != "application/grib;edition=2" {
		t.Errorf("outcome = %+v, want libmagic's label", out[0])
	}
}

// exiftool's group names are case-insensitive, so excluding "file" excludes
// the File group as "File" does; the type must survive it.
func TestReadMetadataTypeSurvivesALowerCaseFileExclusion(t *testing.T) {
	p := metadataProcessor(t, Config{})
	files := metadataFiles(t)
	got, _, err := p.ReadMetadata(context.Background(), []string{files["photo.jpg"]}, MetadataOptions{Exclude: []string{"file"}, Type: true})
	if err != nil {
		t.Fatal(err)
	}
	if got[0].MIMEType != "image/jpeg" {
		t.Errorf("MIMEType = %q with \"file\" excluded, want image/jpeg (or the call refused)", got[0].MIMEType)
	}
}

// A file changed during a batch call is reported as changed, and only it.
func TestBatchCallsReportAChangedInput(t *testing.T) {
	p := metadataProcessor(t, Config{})
	files := metadataFiles(t)
	paths := []string{files["photo.jpg"], files["notes.txt"], files["doc.pdf"]}
	p.beforeRead = func() {
		f, err := os.OpenFile(files["notes.txt"], os.O_WRONLY|os.O_APPEND, 0)
		if err != nil {
			t.Error(err)
			return
		}
		_, _ = f.WriteString("changed")
		_ = f.Close()
	}
	types, _, err := p.DetectType(context.Background(), paths, TypeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	meta, _, err := p.ReadMetadata(context.Background(), paths, MetadataOptions{Fast: 2, Exclude: referenceExclude})
	if err != nil {
		t.Fatal(err)
	}
	for i := range paths {
		if want := i == 1; errors.Is(types[i].Err, ErrInputChanged) != want || errors.Is(meta[i].Err, ErrInputChanged) != want {
			t.Errorf("input %d: %v and %v, want ErrInputChanged %v", i, types[i].Err, meta[i].Err, want)
		}
	}
}

// A run that answers some files and not others runs only the others again,
// each alone.
func TestABatchRunThatLeavesAFileUnansweredRunsItAlone(t *testing.T) {
	var sizes []int
	p := argvProcessor(t, Config{Metadata: true}, func(_ context.Context, spec runSpec, stdout, _ io.Writer) (toolResult, error) {
		sizes = append(sizes, len(spec.Inputs))
		refs := spec.Args[slices.Index(spec.Args, "--")+1:]
		var entries []string
		for i, ref := range refs {
			if i == 1 && len(refs) > 1 {
				continue
			}
			entries = append(entries, fmt.Sprintf(`{"SourceFile":%q,"XMP:Note":"n"}`, ref))
		}
		_, _ = io.WriteString(stdout, "["+strings.Join(entries, ",")+"]")
		return toolResult{}, nil
	})
	paths := []string{writeFile(t, "a", []byte("a")), writeFile(t, "b", []byte("b")), writeFile(t, "c", []byte("c"))}
	got, _, err := p.ReadMetadata(context.Background(), paths, MetadataOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for i, r := range got {
		if r.Err != nil || string(r.Tags["XMP:Note"]) != `"n"` {
			t.Errorf("file %d: %+v", i, r)
		}
	}
	if !slices.Equal(sizes, []int{3, 1}) {
		t.Errorf("runs of %v inputs, want [3 1]", sizes)
	}
}

// A batch of the most inputs a call takes goes through the sandbox and its
// confinement in one run, every descriptor readable.
func TestBatchCallsTakeTheMostInputsInOneRun(t *testing.T) {
	f := &failingRunner{marker: "BOOM"}
	p := hostileProcessor(t, f, Config{})
	dir := t.TempDir()
	jpeg := decodeHex(t, exifJPEGHex)
	paths := make([]string, maxBatchInputs)
	for i := range paths {
		paths[i] = filepath.Join(dir, fmt.Sprintf("p%03d.jpg", i))
		if err := os.WriteFile(paths[i], jpeg, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	types, _, err := p.DetectType(context.Background(), paths, TypeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	meta, _, err := p.ReadMetadata(context.Background(), paths, MetadataOptions{Fast: 2, Exclude: referenceExclude})
	if err != nil {
		t.Fatal(err)
	}
	for i := range paths {
		if types[i].Type != "image/jpeg" || string(meta[i].Tags["EXIF:Make"]) != `"TestMake"` {
			t.Fatalf("file %d: %+v, %+v", i, types[i], meta[i])
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if want := []int{maxBatchInputs, maxBatchInputs}; !slices.Equal(f.sizes, want) {
		t.Errorf("runs of %v inputs, want %v", f.sizes, want)
	}
	if c := p.Confinement(); !c.Confined {
		t.Logf("not confined here: %s", c.Reason)
	}
}

// exiftool matches a group named in --Group:all in every family, not only
// family 0: "Main" (family 3) and "Copy0" (family 4) name every tag of the
// file, ExifTool:Error among them, and "all" names every group. A file exiftool cannot read has its error
// whatever group is excluded.
func TestReadMetadataReportsTheErrorWhateverGroupIsExcluded(t *testing.T) {
	p := metadataProcessor(t, Config{})
	files := metadataFiles(t)
	if _, _, err := p.ReadMetadata(context.Background(), []string{files["junk"]}, MetadataOptions{Exclude: []string{"all"}}); !errors.Is(err, ErrInvalidRequest) {
		t.Errorf("excluding all: err = %v, want ErrInvalidRequest", err)
	}
	for _, group := range []string{"Main", "Copy0", "System", "Other"} {
		got, _, err := p.ReadMetadata(context.Background(), []string{files["junk"]}, MetadataOptions{Fast: 2, Exclude: []string{group}})
		if err != nil {
			t.Fatal(err)
		}
		if !errors.Is(got[0].Err, ErrUnsupportedType) {
			t.Errorf("exclude %s: err = %v, tags %s; want exiftool's error", group, got[0].Err, tagsJSON(got[0]))
		}
	}
}

// File:MIMEType is in family 2's "Other" group, so excluding "Other" through
// exiftool's arguments removes the type the library reads.
func TestReadMetadataTypeSurvivesAnExclusionOfAnotherFamily(t *testing.T) {
	p := metadataProcessor(t, Config{})
	files := metadataFiles(t)
	got, _, err := p.ReadMetadata(context.Background(), []string{files["photo.jpg"]}, MetadataOptions{Exclude: []string{"Other"}, Type: true})
	if err != nil {
		t.Fatal(err)
	}
	if got[0].Err != nil || got[0].MIMEType != "image/jpeg" {
		t.Errorf("MIMEType = %q, err %v with \"Other\" excluded, want image/jpeg (or the call refused)", got[0].MIMEType, got[0].Err)
	}
}

// exiftool's "File header is all binary zeros" (and "... binary 0xff's", and
// without -fast "Entire file is ...") comes from the branch where it found no
// type, as "Unknown file type" does: such a file is of no type, not a
// malformed file of one.
func TestReadMetadataFileOfOneRepeatedByteIsOfNoType(t *testing.T) {
	p := metadataProcessor(t, Config{})
	zeros := writeFile(t, "zeros", make([]byte, 64))
	ones := writeFile(t, "ones", bytes.Repeat([]byte{0xff}, 64))
	for _, fast := range []int{0, 2} {
		got, _, err := p.ReadMetadata(context.Background(), []string{zeros, ones}, MetadataOptions{Fast: fast})
		if err != nil {
			t.Fatal(err)
		}
		for i, name := range []string{"zeros", "ones"} {
			if !errors.Is(got[i].Err, ErrUnsupportedType) {
				t.Errorf("fast %d, %s: err = %v; want ErrUnsupportedType", fast, name, got[i].Err)
			}
		}
	}
}

// A container a demuxer recognized and could not read is ErrMalformed, "as
// with a truncated MP4". Not every demuxer says why at -v error: the AVI one
// fails its header without a line (so the file reads as of no container), and
// the Matroska one reports a premature end with an Input/output error, which
// is not "Invalid data found". truncated.avi and truncated.mkv are the first
// 1291 and 282 bytes of clip.mp4 remuxed with -c copy.
func TestProbeStreamsReportsATruncatedContainerAsMalformed(t *testing.T) {
	p := metadataProcessor(t, Config{})
	mkv := writeFile(t, "truncated.mkv", readTestdata(t, "probe/truncated.mkv"))
	if _, _, err := p.ProbeStreams(context.Background(), mkv, ProbeOptions{}); !errors.Is(err, ErrMalformed) {
		t.Errorf("truncated.mkv: err = %v, want ErrMalformed", err)
	}
	// The AVI demuxer fails its header without a word, which ffprobe's output
	// does not tell from a file of no container: it is an error, and
	// ErrUnsupportedType is what the library can say of it.
	avi := writeFile(t, "truncated.avi", readTestdata(t, "probe/truncated.avi"))
	if _, _, err := p.ProbeStreams(context.Background(), avi, ProbeOptions{}); err == nil {
		t.Error("truncated.avi: no error")
	}
}
