//go:build linux && (amd64 || arm64)

package media

import (
	"context"
	"io"
	"os"
	"strings"
	"testing"
)

// playHostileReader makes the "pdftotext" runs of p the test binary, playing
// the fake tool command with the same sandbox, limits and confinement a real
// reader gets: it keeps the run's arguments out of the way and changes
// nothing else.
func playHostileReader(t *testing.T, p *Processor) (play func(command ...string)) {
	t.Helper()
	var command []string
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	p.tools["pdftotext"] = self
	inner := p.start
	p.start = func(ctx context.Context, spec runSpec, stdout, stderr io.Writer) (toolResult, error) {
		spec.Args = append([]string{"--tool"}, command...)
		if _, err := os.Stat(nixStore); err == nil && spec.Confine != nil {
			// The test binary may load the C library from the store.
			spec.Confine.Exec = append(spec.Confine.Exec, nixStore)
		}
		return inner(ctx, spec, stdout, stderr)
	}
	return func(c ...string) { command = c }
}

func hostileReaderProcessor(t *testing.T, cfg Config) *Processor {
	t.Helper()
	requireTools(t, "pdftotext")
	cfg.TextTypes = []string{typePDF}
	return requireProcessorWith(t, cfg)
}

func readerOutput(t *testing.T, p *Processor) string {
	t.Helper()
	pdf := []byte("%PDF-1.4\n")
	_, body := mustExtract(t, p, typePDF, pdf, TextOptions{})
	return strings.TrimSpace(body)
}

// A reader cannot make a socket, whatever it is asked to do.
func TestHostileReaderCannotOpenASocket(t *testing.T) {
	p := hostileReaderProcessor(t, Config{})
	playHostileReader(t, p)("sockets")
	got := readerOutput(t, p)
	for _, line := range []string{"socket 1", "socketpair 1", "io_uring_setup 1", "io_uring_enter 1", "io_uring_register 1"} {
		if !strings.Contains(got, line) {
			t.Errorf("reader output %q lacks %q: the sandbox let a socket call through", got, line)
		}
	}
}

// A reader reads its input and no other file: not a sibling of the input, not
// a file elsewhere, and not what it could reach by another name for either.
func TestHostileReaderCannotReadAFileOutsideItsInput(t *testing.T) {
	p := hostileReaderProcessor(t, Config{})
	if !p.Confinement().Confined {
		t.Skipf("the host does not confine runs: %s", p.Confinement())
	}
	secret := writeFile(t, "secret", []byte("secret"))
	dir, check := canaryDir(t, "canary")
	home := writeFile(t, "home-file", []byte("x"))
	play := playHostileReader(t, p)
	for _, path := range []string{secret, dir + "/canary", home, "/etc/passwd"} {
		play("open", path, "r")
		if got := readerOutput(t, p); got != "errno 13" {
			t.Errorf("open %s: %q, want errno 13 (EACCES)", path, got)
		}
	}
	check()
	play("read-input")
	if got := readerOutput(t, p); !strings.HasPrefix(got, "read %PDF-1.4") {
		t.Errorf("reading the input descriptor: %q", got)
	}
}

// A reader follows no reference in its input to another file, also where the
// host gives no confinement: pandoc's LaTeX reader reads what \input and
// \include name, and its DocBook reader what an external entity or an
// XInclude names. The sandbox is on and only Landlock is absent, as on a
// kernel without it.
func TestReaderFollowsNoReferenceWithoutConfinement(t *testing.T) {
	t.Parallel()
	requireTools(t, "pandoc")
	p := requireProcessorWith(t, Config{TextTypes: []string{"text/x-tex", "application/docbook+xml"}})
	p.confinement = Confinement{Reason: "the host has no Landlock"}
	secret := writeFile(t, "secret.tex", []byte("canary-secret-text"))
	for name, c := range map[string]struct{ typ, src string }{
		"latex input":      {"text/x-tex", `\documentclass{article}\begin{document}before \input{` + secret + `} after\end{document}`},
		"latex include":    {"text/x-tex", `\documentclass{article}\begin{document}before \include{` + strings.TrimSuffix(secret, ".tex") + `} after\end{document}`},
		"docbook entity":   {"application/docbook+xml", `<?xml version="1.0"?><!DOCTYPE article [<!ENTITY x SYSTEM "file://` + secret + `">]><article><para>before &x; after</para></article>`},
		"docbook xinclude": {"application/docbook+xml", `<?xml version="1.0"?><article xmlns:xi="http://www.w3.org/2001/XInclude"><para>before <xi:include href="` + secret + `" parse="text"/> after</para></article>`},
	} {
		_, body, err := extractBytes(t, p, c.typ, []byte(c.src), TextOptions{})
		if strings.Contains(body, "canary-secret-text") {
			t.Errorf("%s: the text holds the other file's content: %q (err %v)", name, body, err)
		}
	}
}
