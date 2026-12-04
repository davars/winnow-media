package media

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"syscall"
)

// runSpec is one process to run: the tool's path, arguments, whole
// environment and working directory.
type runSpec struct {
	Tool string
	Args []string
	Env  []string
	Dir  string
	// Inputs are regular files the process inherits, open for reading, as
	// descriptors 3 and on in order. The caller keeps them open until the run
	// ends; the runner does not close them.
	Inputs []*os.File
	// Confine, when not nil, limits the files the process can reach to those
	// it lists. The sandbox runner applies it; the direct runner does not.
	Confine *confinement
	// Limits, when not nil, replace the sandbox runner's own limits for this
	// process. The direct runner applies no limits.
	Limits *rlimits
}

// toolResult is how a run ended, when the runner delivered a report.
type toolResult struct {
	// Err is set when the runner itself failed: the sandbox could not be
	// applied, or the tool or its descendants could not be started or cleared.
	Err string `json:",omitempty"`
	// Signal is the signal that killed the tool, or 0.
	Signal int
	// Code is the tool's exit code when Signal is 0.
	Code int
	// Usage is what the tool and its descendants consumed, or nil when the
	// runner could not measure it.
	Usage *Usage
	// CPULimit is set when the tool was killed at its CPU limit: by the
	// runner at the budget, or by the kernel at the limit behind it.
	CPULimit bool
}

// runner starts one process, with its standard output and error going to the
// writers, and waits for it. It returns how the run ended, with the usage of
// the tool and its descendants; the error is non-nil when no outcome was
// delivered. Cancelling ctx kills the process and everything it started.
type runner func(ctx context.Context, spec runSpec, stdout, stderr io.Writer) (toolResult, error)

// toolRun runs one tool by name to completion, with in, when not nil, as its
// input descriptor.
type toolRun func(ctx context.Context, in *os.File, name string, args ...string) (runResult, error)

// renderRun marks the tool runs of a context as render runs: they work in dir,
// which the caller made and removes. Where the Processor confines render runs,
// they are confined to it, the input, the tool and a fixed set of system
// files. policyDir, when not empty, is the
// ImageMagick configuration directory they read, read are further
// directories they may read, and env is added to their environment. A
// transcode run is a render run.
type renderRun struct {
	dir, policyDir string
	read, env      []string
}

type runLimitsKey struct{}

// withRunLimits returns ctx with l as the limits of its tool runs, in place of
// the Processor's.
func withRunLimits(ctx context.Context, l rlimits) context.Context {
	return context.WithValue(ctx, runLimitsKey{}, l)
}

type stdoutKey struct{}

// withStdout returns ctx directing the standard output of its tool runs to w,
// which a run's result then does not carry. A write error stops the copy of
// the output; w stops the run itself when it wants the tool ended.
func withStdout(ctx context.Context, w io.Writer) context.Context {
	return context.WithValue(ctx, stdoutKey{}, w)
}

type renderRunKey struct{}

// withRenderRun returns ctx marking its tool runs as render runs in rr.
func withRenderRun(ctx context.Context, rr renderRun) context.Context {
	return context.WithValue(ctx, renderRunKey{}, rr)
}

// runTool runs one tool through the Processor's runner, with in, when not nil,
// as its input descriptor. A run in a context from withRenderRun works in the
// render run's directory, which it leaves in place, and is confined where the
// Processor's render runs are (see Processor.Confinement); any other works in
// a directory of its own that it removes.
func (p *Processor) runTool(ctx context.Context, in *os.File, name string, args ...string) (runResult, error) {
	var inputs []*os.File
	if in != nil {
		inputs = []*os.File{in}
	}
	return p.runToolOn(ctx, inputs, name, args...)
}

// runToolOn is runTool with several inputs, which the tool inherits as
// descriptors 3 and on.
func (p *Processor) runToolOn(ctx context.Context, inputs []*os.File, name string, args ...string) (runResult, error) {
	path, ok := p.tools[name]
	if !ok {
		return runResult{}, fmt.Errorf("unknown tool %q", name)
	}
	if err := requireInput(inputs, args); err != nil {
		return runResult{}, err
	}
	spec := runSpec{Tool: path, Args: args, Dir: p.dir, Inputs: inputs}
	if rr, ok := ctx.Value(renderRunKey{}).(renderRun); ok {
		spec.Env, spec.Dir = append(p.environFor(rr.dir, cmp.Or(rr.policyDir, p.dir)), rr.env...), rr.dir
		extra := rr.read
		if rr.policyDir != "" {
			extra = append([]string{rr.policyDir}, extra...)
		}
		if p.confinement.Confined {
			spec.Confine = renderConfinement(path, rr.dir, extra...)
		}
	} else {
		tmp, err := p.runTempDir()
		if err != nil {
			return runResult{}, err
		}
		defer func() { _ = os.RemoveAll(tmp) }()
		spec.Env = p.environ(tmp)
	}
	if l, ok := ctx.Value(runLimitsKey{}).(rlimits); ok {
		spec.Limits = &l
	}
	var stdout bytes.Buffer
	var out io.Writer = &stdout
	if w, ok := ctx.Value(stdoutKey{}).(io.Writer); ok {
		out = w
	}
	var stderr headTailBuffer
	res, err := p.start(ctx, spec, out, &stderr)
	tail := bytes.TrimSpace(stderr.bytes())
	return runResult{Stdout: stdout.Bytes(), Stderr: tail, Usage: res.Usage}, runError(ctx, name, res, err, tail)
}

// runError turns the outcome of one run into an error, or nil. A run that
// failed after starting is a *ToolError carrying tail as its Stderr; one the
// sandbox killed at its CPU limit also wraps ErrTimeLimit.
func runError(ctx context.Context, name string, res toolResult, err error, tail []byte) error {
	switch {
	case ctx.Err() != nil:
		return fmt.Errorf("%s: %w", name, ctx.Err())
	case err != nil:
		return fmt.Errorf("%s: %w", name, err)
	case res.Err != "":
		return fmt.Errorf("%s: %s", name, res.Err)
	case res.Signal != 0:
		te := &ToolError{Tool: name, ExitCode: -1, Signal: syscall.Signal(res.Signal), Stderr: tail}
		// The flag can be set for a tool that then died of something else;
		// only a SIGKILL is the CPU limit's own.
		if res.CPULimit && syscall.Signal(res.Signal) == syscall.SIGKILL {
			return fmt.Errorf("%w: %w", ErrTimeLimit, te)
		}
		return te
	case res.Code != 0:
		return &ToolError{Tool: name, ExitCode: res.Code, Stderr: tail}
	}
	return nil
}

// composeFrames runs a frame compositor through the Processor's runner, under
// the same limits as any tool: the GIF compositor, which is this executable
// started again with compositorEnv set, or the external tool the request
// names; in is its input, when not nil. onFrame is called, in order, with the
// path of each frame as the compositor finishes it; if it fails the compositor
// is stopped and its error returned. The usage returned covers the compositor.
func (p *Processor) composeFrames(ctx context.Context, in *os.File, req composeRequest, onFrame func(composedFrame) error) (*Usage, error) {
	var inputs []*os.File
	if in != nil {
		inputs = []*os.File{in}
	}
	if err := requireInput(inputs, req.args()); err != nil {
		return nil, err
	}
	tmp, err := p.runTempDir()
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	spec := runSpec{Args: req.args(), Dir: p.dir, Inputs: inputs}
	name := "gif compositor"
	if req.external != "" {
		path, ok := p.tools[req.external]
		if !ok {
			return nil, fmt.Errorf("unknown tool %q", req.external)
		}
		spec.Tool, spec.Env, name = path, p.environ(tmp), req.external
	} else {
		exe, err := os.Executable()
		if err != nil {
			return nil, err
		}
		spec.Tool, spec.Env = exe, []string{compositorEnv + "=1"}
	}
	parent := ctx
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	lines := &frameLines{dir: req.dir, onFrame: onFrame}
	var stderr headTailBuffer
	res, err := p.start(ctx, spec, stopOnError{lines, cancel}, &stderr)
	usage := res.Usage
	if lines.err != nil {
		return usage, lines.err
	}
	runErr := runError(parent, name, res, err, bytes.TrimSpace(stderr.bytes()))
	if te := (*ToolError)(nil); errors.As(runErr, &te) && bytes.Contains(te.Stderr, []byte(notConsumedMessage)) {
		runErr = fmt.Errorf("%w: %w", ErrTimeLimit, runErr)
	}
	return usage, runErr
}

// stopOnError is a writer that calls stop when its writes fail, so that a
// producer whose output is refused is cancelled instead of left running with
// nobody reading it.
type stopOnError struct {
	w    io.Writer
	stop func()
}

func (s stopOnError) Write(p []byte) (int, error) {
	n, err := s.w.Write(p)
	if err != nil {
		s.stop()
	}
	return n, err
}
