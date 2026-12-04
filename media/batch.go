package media

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"time"
)

// The fixed limits of the calls that read a batch of files in one tool run.
const (
	// maxBatchInputs is the ceiling of BatchLimits.MaxInputs, which a zero
	// value stands for. Each input is a descriptor the tool holds; the gain of
	// more files flattens by about 32 (docs/measurements.md#batched-types-and-metadata).
	maxBatchInputs = 256
	// maxBatchBytes is the ceiling of BatchLimits.MaxBytes, which a zero
	// value stands for.
	maxBatchBytes = 1 << 40
	// batchOutputBase and batchOutputPerInput size the most standard output a
	// batch run may print, which maxBatchOutput bounds.
	batchOutputBase     = 4 << 20
	batchOutputPerInput = 1 << 20
	maxBatchOutput      = 64 << 20
	// batchShareDivisor makes the share of a run's time limit that each input
	// past the first adds to a batch's: a tenth.
	batchShareDivisor = 10
)

// BatchLimits bound one call that reads several files in a single tool run.
// A negative field is refused with ErrInvalidRequest.
type BatchLimits struct {
	// MaxInputs is the most files the call takes, at most 256. Zero means 256.
	// More are refused with ErrInvalidRequest.
	MaxInputs int
	// MaxBytes is the most the files' sizes may total, at most 1 TiB. Zero
	// means 1 TiB. More are refused with ErrTooLarge before any file is read;
	// a file larger than MaxBytes is refused the same way, so the caller
	// groups the largest files in calls of their own with a limit that holds
	// them.
	MaxBytes int64
	// WallTime is the wall-clock time one tool run may take, whatever the
	// number of files. Zero means Resources.TimeLimit for the first file and a
	// tenth of it for each further one. A run that reaches it is ended, and the
	// files it was reading are run again, one at a time, under the same limit
	// or, for zero, the time of one file.
	WallTime time.Duration
}

// batchLimits are BatchLimits resolved.
type batchLimits struct {
	inputs int
	bytes  int64
	wall   time.Duration
}

func (l BatchLimits) resolve() (batchLimits, error) {
	switch {
	case l.MaxInputs < 0 || l.MaxInputs > maxBatchInputs:
		return batchLimits{}, invalid("Limits.MaxInputs %d is not in 0 to %d", l.MaxInputs, maxBatchInputs)
	case l.MaxBytes < 0 || l.MaxBytes > maxBatchBytes:
		return batchLimits{}, invalid("Limits.MaxBytes %d is not in 0 to %d", l.MaxBytes, int64(maxBatchBytes))
	case l.WallTime < 0:
		return batchLimits{}, invalid("Limits.WallTime is negative: %v", l.WallTime)
	}
	out := batchLimits{inputs: l.MaxInputs, bytes: l.MaxBytes, wall: l.WallTime}
	if out.inputs == 0 {
		out.inputs = maxBatchInputs
	}
	if out.bytes == 0 {
		out.bytes = maxBatchBytes
	}
	return out, nil
}

// scaledSeconds returns base seconds plus a tenth of it, rounded up, for each
// input past the first, saturating where a Duration of it could not hold.
func scaledSeconds(base uint64, n int) uint64 {
	const most = uint64(math.MaxInt64 / int64(time.Second))
	base = min(base, most)
	return min(base+(base+batchShareDivisor-1)/batchShareDivisor*uint64(max(n-1, 0)), most)
}

// batchTool is one tool whose run reads a batch of files.
type batchTool[T any] struct {
	// name is the program.
	name string
	// args returns the whole argument list for the inputs' refs.
	args func(refs []string) []string
	// parse reads the standard output of a run over refs, and returns the
	// outcome for each ref in order: nil for a ref the output has no answer
	// for. It returns an error for output it cannot read at all.
	parse func(stdout []byte, refs []string) ([]*batchOutcome[T], error)
	// exitOKWithOutput says that a run that exited with a non-zero status
	// still delivered usable output, as exiftool's does when it warns.
	exitOKWithOutput bool
}

// batchInput is one file of a batch call.
type batchInput struct {
	f   *os.File
	abs string
	id  fileID
	err error
}

// batchOutcome is the answer or the error for one input.
type batchOutcome[T any] struct {
	answer T
	err    error
}

// openBatch opens the files at paths; an input that cannot be read has its err
// set. The caller closes every f.
func (p *Processor) openBatch(paths []string, lim batchLimits) ([]batchInput, error) {
	if len(paths) == 0 {
		return nil, invalid("no input")
	}
	if len(paths) > lim.inputs {
		return nil, invalid("%d inputs, the limit is %d", len(paths), lim.inputs)
	}
	ins := make([]batchInput, len(paths))
	var total int64
	for i, path := range paths {
		f, abs, info, err := p.openRegularWithin(path, math.MaxInt64)
		if err != nil {
			ins[i].err = err
			continue
		}
		ins[i] = batchInput{f: f, abs: abs, id: idOf(info)}
		if info.Size() > lim.bytes || total > lim.bytes-info.Size() {
			closeBatch(ins)
			return nil, tooLarge("the files total more than the limit of %d bytes", lim.bytes)
		}
		total += info.Size()
	}
	return ins, nil
}

func closeBatch(ins []batchInput) {
	for _, in := range ins {
		if in.f != nil {
			_ = in.f.Close()
		}
	}
}

// capWriter collects a tool's standard output up to max bytes, and calls stop
// and fails once there is more.
type capWriter struct {
	buf  bytes.Buffer
	max  int
	stop func()
	full bool
}

func (w *capWriter) Write(b []byte) (int, error) {
	if w.full || w.buf.Len()+len(b) > w.max {
		if !w.full {
			w.full = true
			w.stop()
		}
		return 0, io.ErrShortWrite
	}
	return w.buf.Write(b)
}

// runBatch reads the files at paths with tool, and returns one outcome for
// each in order, or an error that is the call's: ctx ending, a closed
// Processor, a refused request.
//
// The files go to one tool run. If that run fails, or leaves a file without an
// answer, those files are run one at a time, so that a file that takes the
// tool down costs only its own answer.
func runBatch[T any](ctx context.Context, p *Processor, m *meter, paths []string, bl BatchLimits, tool batchTool[T]) ([]batchOutcome[T], error) {
	lim, err := bl.resolve()
	if err != nil {
		return nil, err
	}
	ins, err := p.openBatch(paths, lim)
	if err != nil {
		return nil, err
	}
	defer closeBatch(ins)
	dir, release, err := p.inputDir()
	if err != nil {
		return nil, err
	}
	defer release()

	out := make([]batchOutcome[T], len(ins))
	var live []int
	for i, in := range ins {
		if in.err != nil {
			out[i].err = in.err
			continue
		}
		live = append(live, i)
	}
	if len(live) > 0 {
		b := &batchRun[T]{p: p, m: m, tool: tool, ins: ins, dir: dir, lim: lim, out: out}
		if err := b.run(ctx, live); err != nil {
			return nil, err
		}
	}
	for i, in := range ins {
		if out[i].err == nil && in.err == nil {
			if changed := inputChanged(in.f, in.id); changed != nil {
				out[i] = batchOutcome[T]{err: changed}
			}
		}
	}
	return out, nil
}

type batchRun[T any] struct {
	p    *Processor
	m    *meter
	tool batchTool[T]
	ins  []batchInput
	dir  string
	lim  batchLimits
	out  []batchOutcome[T]
}

// run fills the outcomes of the inputs at idx with one tool run over them,
// then one run each for those that run did not answer. The error is the
// call's.
func (b *batchRun[T]) run(ctx context.Context, idx []int) error {
	unanswered, err := b.once(ctx, idx)
	if err != nil {
		return err
	}
	for _, i := range unanswered {
		if _, err := b.once(ctx, []int{i}); err != nil {
			return err
		}
	}
	return nil
}

// once runs the tool over the inputs at idx and sets the outcome of each it
// answers. The inputs it does not answer are returned, to be run alone; for a
// run of one input, a failure is that input's error and none is returned.
func (b *batchRun[T]) once(ctx context.Context, idx []int) (unanswered []int, err error) {
	res := b.p.res
	wall := b.lim.wall
	if wall == 0 {
		wall = time.Duration(scaledSeconds(uint64(res.TimeLimit/time.Second), len(idx))) * time.Second
	}
	limits := rlimitsFor(res)
	limits.CPU = scaledSeconds(limits.CPU, len(idx))
	runDir, err := b.p.runTempDir()
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(runDir) }()

	files := make([]*os.File, len(idx))
	refs := make([]string, len(idx))
	for pos, i := range idx {
		files[pos] = b.ins[i].f
		if refs[pos], err = inputRefAt(b.dir, pos, i, b.ins[i].abs); err != nil {
			return nil, err
		}
	}
	runCtx, cancel := context.WithTimeout(ctx, wall)
	defer cancel()
	outBuf := &capWriter{max: min(batchOutputBase+batchOutputPerInput*len(idx), maxBatchOutput), stop: cancel}
	runCtx = withRunLimits(withRenderRun(withStdout(runCtx, outBuf), renderRun{dir: runDir}), limits)
	if b.p.beforeRead != nil {
		b.p.beforeRead()
	}
	r, runErr := b.p.runToolOn(runCtx, files, b.tool.name, b.tool.args(refs)...)
	b.m.add(r.Usage)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	stdout := outBuf.buf.Bytes()
	var te *ToolError
	switch {
	case outBuf.full:
		runErr = tooLarge("the tool printed more than %d bytes", outBuf.max)
	case errors.Is(runErr, context.DeadlineExceeded):
		runErr = fmt.Errorf("%w: the run reached its wall time limit of %v", ErrTimeLimit, wall)
	case runErr != nil && b.tool.exitOKWithOutput && errors.As(runErr, &te) && te.Signal == 0 && te.ExitCode > 0 && len(stdout) > 0:
		runErr = nil
	}
	var outcomes []*batchOutcome[T]
	if runErr == nil {
		outcomes, runErr = b.tool.parse(stdout, refs)
	}
	if runErr != nil {
		if len(idx) == 1 {
			b.out[idx[0]].err = runErr
			return nil, nil
		}
		return idx, nil
	}
	for pos, i := range idx {
		switch {
		case outcomes[pos] != nil:
			b.out[i] = *outcomes[pos]
		case len(idx) == 1:
			b.out[i].err = errors.New("the tool gave no answer")
		default:
			unanswered = append(unanswered, i)
		}
	}
	return unanswered, nil
}
