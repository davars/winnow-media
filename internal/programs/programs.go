// Package programs lists the programs package media can run. The flake's
// closure check reads it through internal/cmd/toolprobe.
package programs

import "slices"

var names = []string{"magick", "ffmpeg", "ffprobe", "webp-frames", "pdfinfo", "pdftoppm", "pdftotext", "pandoc", "lynx", "catdoc", "catppt", "xls2csv", "file", "exiftool"}

// Names returns the programs package media can run, whichever its Config: a
// Processor runs pdfinfo and pdftoppm only when Config.RenderTypes names
// application/pdf, and the programs that read text only for the types
// Config.TextTypes names, file only when Config.TypeDetection is set and
// exiftool only when Config.Metadata is, and a tool directory built without their
// packages lacks them. The
// result is a copy.
func Names() []string { return slices.Clone(names) }
