// Package media turns an untrusted image, animation or video file into
// upright, sized, sRGB images: stills, the frames of an animation or video,
// and animated WebPs of them, in the formats and sizes a caller asks for. It
// also transcodes a video into a WebM or MP4 file. It runs ImageMagick,
// ffmpeg and a WebP compositor as external programs, under limits and, on
// Linux, in a sandbox.
//
// A [Processor] holds the configuration and runs the tools. [Processor.Open]
// admits one file and returns a [Source] without decoding a pixel.
// [Source.Info] describes the file, and [Source.Encode] writes the frames and
// region a [Select] names into an empty directory, once for each [Encoding]
// it is given. A Source can be encoded from as often as the caller likes
// until it is closed. [Types] lists the types that are read; the outputs are
// JPEG, WebP and PNG. [Source.Transcode] writes a video Source as one video
// file (see Transcoding). The examples show each step.
//
// # Kinds
//
// [Info.Kind] says how a Source's frames are read, and is the one field to
// switch on: Info.Images, Info.Animation and Info.Video are each filled in for
// their own kind only.
//
//   - A [Still] is an image file. It may hold several images (TIFF pages, icon
//     sizes), which are selected by index.
//   - An [Animation] is a GIF or an animated WebP. Its frames are counted, and
//     selected by index or by time. Every GIF is an Animation, a GIF of one
//     frame included, and so is every WebP marked as animated; treating a
//     one-frame animation as a still is the caller's choice.
//   - A [Video] is sampled by time.
//
// Animations and videos are separate kinds because an animation's frames are
// built on each other, so reading one decodes those before it, while a video
// is sought into by time.
//
// A caller need not know the kind before it calls. [OpenOptions.KeepDecode]
// may be set for any file, and a [FrameSelection] that does not apply to the
// Source's kind is refused with [ErrInvalidRequest] before any tool runs.
//
// # What a Source keeps
//
// One Encode decodes its frames once for all of its Encodings. Between calls:
//
//   - A still keeps nothing, so every Encode decodes it again, unless the
//     Source was opened with OpenOptions.KeepDecode.
//   - An animation keeps the composited frames of its most recent call, so a
//     call for some of the same frames does not decode those again.
//   - A video keeps nothing: every Encode samples it afresh.
//
// The exception is an animation whose selected frames exceed
// [Resources.Disk]: it is composited once for each Encoding, a batch of
// frames at a time, and keeps nothing.
//
// A Source holds no process between calls. Until Close it holds the input
// file, open, and a scratch directory under [Config.Dir].
//
// # Admission
//
// Open admits a file before any pixel is decoded:
//
//   - It must be a regular file (else ErrInvalidRequest) of at most
//     Caps.MaxInputBytes (else [ErrTooLarge]).
//   - Its type is taken from its bytes, never from its name, and must be one
//     of [Config.Types]; otherwise the error wraps [ErrUnsupportedType].
//     [OpenOptions.Type] names the type instead, for the few that bytes do
//     not identify (see [Types]).
//   - The sizes its headers declare must be within [Config.Caps] and the
//     fixed limits listed at [Caps]; otherwise the error wraps ErrTooLarge.
//     Two sizes are judged at Encode instead: see Caps.MaxFramePixels.
//
// The decoder is then pinned to that type, so the content can select no other.
//
// Open opens the file once, and the library reads it only through that
// descriptor. On Linux the tools read the same descriptor, so a file later put
// at the same path is never read. Every Encode first checks that the file is
// still the one opened and has not been modified, and returns
// [ErrInputChanged] if it has. A file rewritten in place between that check
// and a tool's read is not detected.
//
// A BMP of 16 bits per pixel or more whose color count, a field that means
// nothing at that depth, exceeds the file's size is refused by ImageMagick as
// short of data. Open reads such a file from a copy, made in Config.Dir, with
// the count zeroed, so that the file decodes as its pixels say; the copy is the
// descriptor's content at Open, and goes with the Source; a file changed
// during the copy is [ErrInputChanged]. Every other BMP is read as it is. A
// BMP with no type named is typed image/bmp however ImageMagick reports it
// (BMP, BMP3 or BMP2).
//
// # Embedded previews
//
// Many camera raw and TIFF files carry JPEG previews whose byte ranges an EXIF
// reader reports. [Processor.ExtractPreview] takes those ranges as
// [PreviewCandidate] hints, keeps those that hold a whole JPEG within the
// caps, copies the one with the longest side into an empty directory, and
// leaves the caller to [Processor.Open] the copy. The file's own type is not
// judged and no tool reads it: only a candidate's bytes, after a marker check
// in Go, reach ImageMagick, under the same policy as any other input.
//
// # Rendering
//
// A PDF or an SVG is never opened as a [Source]: [Types] does not list them,
// and Open refuses them. A caller that names application/pdf in
// [Config.RenderTypes] reads a PDF through [Processor.OpenDocument], which
// admits the file and reads its page boxes, and [Document.Render], which draws
// the pages a [FrameSelection] selects at a [PageScale] into an empty
// directory as PNGs named 000.png and on. One that names image/svg+xml draws
// an SVG with [Processor.RenderSVG], as one PNG named 000.png, opaque on
// white. [RenderTypes] lists what can be named; a nil Config.RenderTypes
// renders nothing and leaves the Processor as it was before rendering
// existed.
//
// A render writes the renderer's own PNG, with no profile and no processing,
// and the caller then opens it with Open like any other file. That puts what
// the renderer made through the same gate, type and caps as any input, and
// leaves the caller the PNG itself where that is what it needs.
//
// Text in a PDF whose fonts are not embedded, and in an SVG, is drawn with the
// host's fonts (see Determinism).
//
// Under the sandbox, render runs, and the runs of the programs that read text,
// are also confined to their files where the kernel has Landlock; see
// Hostile input. [Processor.Confinement] reports
// whether they are, and at which Landlock ABI, and [Config.RequireConfinement]
// makes NewProcessor fail where they cannot be.
//
// # Transcoding
//
// [Source.Transcode] encodes a video's frames and sound into a new file in
// one ffmpeg run, with the encoders and container a [Transcode] names: AV1
// by SVT-AV1 ([SVTAV1]) or HEVC by x265 ([X265]), Opus ([Opus]) or AAC
// ([AAC]), in a [WebM] or an [MP4]. Each is a typed setting the library
// checks before any tool runs; no other encoder option reaches ffmpeg. The
// input is read as for any other call, through the descriptor Open admitted,
// with the demuxer of its type.
//
// The video stream is the caller's, by container index, or by default the
// one Info describes; the audio streams likewise, or by default the one with
// the default disposition, else the first. The video is written upright in
// 8-bit 4:2:0, with no tone mapping of HDR, and the container's metadata
// and chapters are kept.
//
// One encode can run for hours, which no per-Processor limit can follow, so
// each call carries its own [TranscodeLimits]: CPU time, wall time, threads,
// address space and output size. Each but wall time defaults to the
// Processor's bound for any run; wall time defaults to Resources.TimeLimit,
// which no other ffmpeg run is held to. Under the sandbox, where render runs
// are confined (see Hostile input), a transcode run is confined in the same
// way and writes only its output directory.
//
// # Text
//
// [Processor.ExtractText] reads a document as plain text: a PDF, a word
// processor, spreadsheet or presentation file, a web page, a message, or a
// file that is text already. The caller names the type, one of
// [Config.TextTypes] ([TextTypes] lists what can be named), and the library
// checks the bytes against it where they identify it: a PDF has its header, a
// zip package its mimetype entry or content types, an RTF file its opening
// group. The text is written to 000.txt in an empty directory, as valid UTF-8
// of at most [TextOptions.MaxBytes], cut on a rune boundary, and [Text] says
// which reader read it. A nil Config.TextTypes reads none and leaves the
// Processor as it was before text existed.
//
// A PDF is read by pdftotext, a word processor, e-book or RTF file by pandoc,
// HTML by lynx, and a Word, Excel or PowerPoint 97 file by catdoc, catppt or
// xls2csv, each with the arguments the library fixes: explicit input formats,
// since an input has no extension to choose by, no wrapping, UTF-8 output
// and, for pandoc, a heap ceiling of an eighth of the call's address space
// and at most 1 GiB, so that an input that sends the reader into a runaway
// ends with its own error. Their runs are sandboxed as any run is, and
// confined as render runs are (see Hostile input). Readers of zip packages
// and messages run in this process, under limits the library owns: a package of more than 10,000 entries, or whose entries
// decompress to more than 256 MiB together, is refused with [ErrTooLarge],
// whatever the sizes it declares, as is one whose end-of-central-directory
// record declares more than 10,000 entries (it is checked before the directory
// is read) and an input of more than 256 MiB. A file that cannot be read as
// its type, such as ill-formed XML, is [ErrMalformed].
// Each call carries its own [TextLimits].
//
// # Types, metadata and streams
//
// Three calls describe a file without decoding it, each with one program run
// in the sandbox, and confined as render runs are (see Hostile input) where
// [Processor.Confinement] says render runs are, and each reading the file
// where it is, through a descriptor the call opened, with no size limit but
// the call's own (at most 1 TiB): [Config.Caps] does not apply.
// [Processor.DetectType], with [Config.TypeDetection], reports libmagic's media
// type for each of several files, which is libmagic's label and not a type of
// [Types]. [Processor.ReadMetadata], with [Config.Metadata], reads each file's
// tags with exiftool, and can also report exiftool's own opinion of the file's
// type, which names a camera raw file that libmagic calls a TIFF.
// [Processor.ProbeStreams] describes one file's container and streams with
// ffprobe, which a Processor always has.
//
// DetectType and ReadMetadata take a list of files, and a list of one is an
// ordinary call. They give each file its own result and error, in order, so
// that one unreadable file does not fail the others, and the files go to a
// single tool run, which costs a fraction of a run for each file
// (docs/measurements.md#batched-types-and-metadata). The caller chooses how
// many files to give a call: [BatchLimits] caps their number, their sizes
// together and the wall and CPU time of a run, which grow with the number of files
// unless the caller sets it. If a run fails or leaves a file unanswered, each
// of those files is run again alone, so a file that crashes or stalls a tool
// costs only its own answer, and an answer does not depend on which other
// files shared its call. A file with an answer is never run again. The Usage of
// a call covers every run it made.
//
// The tools are given a descriptor of each file, never its name, so nothing a
// file says about itself reaches an argument, and a file replaced while a call
// runs is either the one read or reported with [ErrInputChanged]. ProbeStreams
// opens no protocol but the file protocol and uses only the demuxers of
// [ProbeOptions.Formats], by default those of the video types of [Types], so
// a file that names other inputs, or is of another container, is not followed.
//
// # Lifecycle and concurrency
//
// A Processor and its Sources are safe for concurrent use. Calls on one
// Source run one at a time, and Sources run in parallel; the Processor does
// not limit how many, so the caller does (see Sizing).
//
// The library sets no deadline on a call: pass a context that has one.
// Cancelling a call's context kills its tools and returns an error wrapping
// the context's; an Encode or Transcode waiting its turn on a Source returns
// as soon as its context ends. An Encode or Transcode that fails or is
// cancelled leaves its output directory as it found it and the Source usable,
// though the Source may have dropped what it kept between calls.
//
// Close waits for running calls and does not interrupt them: to stop sooner,
// cancel their contexts first. [Processor.Close] closes every Source and
// [Document] still open. Open, Encode, Transcode, OpenDocument, Render,
// ExtractText, DetectType, ReadMetadata and ProbeStreams after Close return
// [ErrClosed].
//
// # Errors
//
// Callers branch on the sentinels below with errors.Is, on [*ToolError] with
// errors.As, and on the context's own errors. Error text is not part of the
// contract; it carries neither the input's path nor a tool's standard error.
//
//	Error               Meaning                          Retry
//	ErrUnsupportedType  the file's type is not accepted  no, unless the type is
//	                                                     named in OpenOptions.Type
//	ErrTooLarge         the file, or the work asked of   not as called: ask for
//	                    it, is over a limit              less, or raise the limits
//	ErrMalformed        the file is of the type's        no
//	                    bytes but cannot be read as it
//	ErrInvalidRequest   the call is wrong, not the       no: correct the call
//	                    file's content
//	ErrInputChanged     the file is not the one opened   after opening it again
//	ErrClosed           Source or Processor is closed    no: open a new one
//	ErrTimeLimit        a tool reached a time limit      maybe, with larger limits
//	                                                     or on a less loaded host
//	context errors      the caller's context ended       the caller's choice
//	*ToolError          a tool failed, most often on a   unknown
//	                    file its decoder cannot read
//
// An error that is none of these, such as the operating system's for a file
// that cannot be opened, says nothing about a retry. Each sentinel's own
// comment is its full contract. A ToolError's standard error is for
// operators' logs only (see [ToolError.Stderr]).
//
// # Hostile input
//
// With the sandbox, which needs Linux, the package guarantees this of any
// input file:
//
//   - The library chooses the decoder, from the file's bytes and
//     Config.Types. ImageMagick runs under a generated policy that allows only
//     the coders of those types and the few the library uses itself, and
//     denies every delegate and indirect read; ffmpeg may open only the
//     input, with the demuxer of its type, and follows no reference to
//     another file or to the network. [NewProcessor] reads the policy back
//     and fails unless it is the only one in effect. Pandoc, which reads the
//     text of a word processor, e-book, RTF, LaTeX or DocBook file, runs with
//     its own --sandbox, so it follows no reference in its input (a LaTeX
//     \input or \include, an XML external entity or XInclude) to another file
//     or the network, whether or not the host confines the run.
//   - A tool starts with a fixed environment, the input, and its standard
//     streams, and nothing else of the calling process.
//   - A tool cannot create a socket (socket, socketpair and io_uring are
//     denied) or gain privileges, and is limited in CPU time, address space,
//     file size and open files. NewProcessor fails unless it sees these
//     applied.
//   - When a tool exits or its call is cancelled, every process it started
//     is killed.
//
// A PDF is read only by the renderer, [Document.Render], and is never given
// to ImageMagick or ffmpeg. An SVG is read only by ImageMagick's rsvg: coder,
// which draws it with librsvg, under a second policy that allows that coder
// to read and PNG, info and null to write, and denies every delegate, so
// ImageMagick's SVG and MSVG coders, which can run other programs and read
// other files, never see it, and the content cannot choose a coder. A data:
// URL inside an SVG is inline content and is drawn, its image decoded by
// librsvg's own decoders, outside ImageMagick's policy. With the sandbox,
// every render run is also confined by Landlock where the kernel has it
// (Linux 5.13 or later with the Landlock security module enabled): it can
// read the program and its libraries, the system's font and locale files,
// process and CPU information, and the one input file, by its descriptor, not
// a file beside it or one later put at its path, and it can write only in a
// directory of its own. A reference inside the PDF to another file, an
// external stream, a font or CMap path, an attachment or a link action is not
// followed, and the sandbox's socket denial closes the network.
//
// A text reader's program run is confined in the same way: it reads its
// program, libraries and the one input, and writes nothing but its standard
// output and a directory of its own. A transcode run is confined in the same
// way, exactly where [Processor.Confinement] says render runs are, so not when
// both [Config.RenderTypes] is empty and no type in [Config.TextTypes] is read
// by a program. It may also read the host's NUMA topology,
// from which an encoder sizes its threads, and writes only in its output
// directory.
//
// The confinement is best-effort. Where the kernel reports no Landlock, or a
// container's seccomp profile refuses it, NewProcessor still succeeds and
// render runs have the rest of the sandbox (the seccomp filter, the limits,
// no_new_privs) and the policies, but can read and write the calling user's
// files; [Processor.Confinement] says so, and a caller that logs it makes the
// state visible. A caller that needs the confinement sets
// [Config.RequireConfinement], which makes NewProcessor fail on such a host.
// Where the kernel reports Landlock but a probe at startup finds a denied
// access let through, NewProcessor fails whatever RequireConfinement says.
//
// It does not guarantee that the decoders are free of bugs, and it does not
// confine what an exploited tool can reach, except for the files of a render
// or transcode run where confined, as above; a render or transcode run can
// still signal the user's other processes, because scoping signals needs
// Landlock ABI 6 (Linux 6.12), which the supported kernels do not all have.
// Such a tool runs as the calling user: it can read and write that user's
// files and signal that user's other processes. Its resident memory is not
// limited, only its address space. The limit on the processes it may start
// counts all of the user's tasks, and is not enforced for root. A deployment
// for hostile input supplies the rest: a container or equivalent with its
// own unprivileged user, a read-only root filesystem, a memory limit, a size
// limit on Config.Dir, no network and no secrets. It also sets Config.Types
// and Config.Caps; the zero [Config] accepts every type and the largest
// sizes the library can handle.
//
// The sandbox needs Linux 5.11 or later on amd64 or arm64, a mounted /proc,
// and a host that lets an unprivileged process install a seccomp filter, as
// container runtimes do by default. It uses no user namespace and needs no
// privilege. Elsewhere NewProcessor fails unless [Config.Unsandboxed] is set.
// Then only admission, the caps, the policy, the fixed environment and the
// killing of a tool's process group hold: no system call is denied, and no
// limit is set but those ImageMagick and ffmpeg apply to themselves, so
// Resources.CPUTime has no effect. On macOS, where that is the only mode, the
// tools also read the input by its path, so a file put at that path while an
// Encode runs can be read. The package builds for Linux and macOS only.
//
// # Helper processes
//
// The library starts the program's own executable again: as the helper each
// tool runs under in the sandbox, and, in either mode, as the GIF compositor.
// This package's init recognises both by a WINNOW_MEDIA_* marker in the
// environment and never returns. No setup call is needed, in a program or in
// a test binary. Two consequences: the executable must still be at its path
// while the program runs, and package initialization elsewhere in the
// program, which Go may order before this package's, runs in every such
// process, with an otherwise empty environment and before the sandbox
// applies. Keep it free of side effects.
//
// # Determinism
//
// The same input, Config, OpenOptions, Select, Encodings, library version and
// tool binaries give the same output bytes on one architecture. Nothing is
// promised across library versions, tool builds or architectures.
//
// A transcode's bytes depend also on the host: with X265 on its processor
// count, from which x265 sets how many frames it encodes at once, and with
// Opus on its instruction set, which libopus chooses its code paths by. The
// same streams are the same file only with the container's BitExact: without
// it a WebM's identifiers are random, and the muxer interleaves the streams
// by how fast the host ran the encoders.
//
// A render's bytes depend also on the host's fonts when the PDF names fonts it
// does not embed and when the SVG has text: fontconfig reads the system's
// configuration and font directories, and a render is the same only where
// those are the same. An SVG render writes no time into its PNG. The
// library gives a render run no home directory, so a user's own fonts and
// fontconfig files are never read.
//
// # Sizing
//
// [Resources] bounds one tool run. A call runs one tool at a time, except an
// animation whose selected frames exceed Resources.Disk: its compositor
// waits, holding its memory, while ImageMagick encodes each batch. A large
// still takes seconds, and 64 samples of a 4K video take minutes; the
// [measurements] record times and peaks. For the most calls the caller lets
// run at once, plan for:
//
//   - Memory: about that many times the peak of one run. Resources.Memory and
//     Map bound ImageMagick's pixel cache, the largest consumer, but not a
//     tool's other memory. Map is backed by files under Config.Dir, so put
//     Dir on a disk, not in memory.
//   - Disk under Config.Dir: that many times Resources.Disk for ImageMagick's
//     cache, and as much again for each call on a video, whose sampled frames
//     wait there uncompressed (a call that asks for more than Resources.Disk
//     of them is refused with ErrTooLarge). Add what open Sources keep
//     between calls: up to half of Resources.Disk for each KeepDecode Source,
//     and up to Resources.Disk for each animation. These bound the large
//     items, not a call's scratch as a whole, so give Dir a size limit of its
//     own.
//   - A rendered page: pdftoppm's memory is bounded only by the sandbox's
//     address space limit, not by Resources.Memory and Map. A page of 16384 by
//     16384 pixels holds 768 MiB of pixels, and measured 1.8 GiB at its peak
//     with a full-page image to decode, beside the page's PNG on disk. An SVG
//     drawing takes ImageMagick's pixel cache as any image does. Each render
//     run also reads the host's fonts afresh.
//   - Time: Resources.TimeLimit is wall-clock time ImageMagick may spend on
//     one image, and Resources.CPUTime the CPU time of one tool run over all
//     its threads. Neither bounds a call, which may run many tools (see
//     Lifecycle and concurrency).
//   - A transcode: one run, held to its TranscodeLimits instead. The
//     encoders use every processor the run may use whatever
//     TranscodeLimits.Threads says, and their peak address space exceeds the
//     default limit for a 4K source; the measurements give the cost of an
//     hours-long and a 4K encode. Its output is written in place, in the
//     caller's directory.
//
// # Compatibility
//
// From v1 the module follows Go's compatibility rules for its exported
// identifiers. Also covered: what a zero value means, which inputs and
// requests are refused and with which sentinel, and the names and order of
// the files Encode and Transcode write.
//
// Limits only loosen: the ceilings and fixed limits at Caps, the ceilings a
// zero Encoding.MaxEdge and MaxArea stand for, and [MaxVideoSamples] may rise
// in a later v1 release but do not fall, so a request one v1 release accepts
// is not refused by a later one for being over them.
//
// Not covered: output bytes (see Determinism), error text, the versions of
// the tools, the defaults of Resources, and the set Types returns, which may
// grow. A deployment sets the fields it relies on; a nil Config.Types follows
// Types, so a deployment for hostile input names its types.
//
// [RenderTypes] and [TextTypes] may grow, and [Types] never lists a type that
// only a renderer or a text reader reads.
//
// The ranges a Transcode's settings accept may widen in a later v1 release
// but do not narrow.
//
// Later versions may add fields to the structs, values to [Kind] and
// [Format], encoders and containers for a Transcode, and sentinels, so that an
// error which wraps none now may wrap one later: write struct literals with
// field names, and give a switch over a Kind or Format a default case.
//
// # Testing
//
// Processor and Source are concrete types. Code that uses them is easiest to
// test behind a small interface of its own, with a fake in unit tests. Tests
// that run the real tools need the tools on PATH, as in the development shell
// of the module's Nix flake, and a host the sandbox supports: on macOS they
// set Config.Unsandboxed. Give each a Config.Dir of its own, such as
// t.TempDir(), and skip where NewProcessor fails for want of either.
//
// [measurements]: https://github.com/davars/winnow-media/blob/main/docs/measurements.md
package media
