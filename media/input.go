package media

import (
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"regexp"
	"strconv"

	"golang.org/x/sys/unix"
)

// firstInputFD is the first descriptor after the standard three, where
// os/exec puts the first of Cmd.ExtraFiles, and where every runner puts the
// first input; the next inputs follow it.
const firstInputFD = 3

// inputFDPath names, inside a tool, descriptor 3, where every runner puts the
// input. On Linux, opening it reopens the file the descriptor holds, however
// the file is named or linked now, with an offset of its own.
const inputFDPath = "/dev/fd/3"

// inputFDPathAt names, inside a tool, the descriptor of input i of a run that
// has several.
func inputFDPathAt(i int) string { return "/dev/fd/" + strconv.Itoa(firstInputFD+i) }

// input is where the Go side of the package reads an input from: the
// descriptor a Source holds.
type input struct {
	f *os.File
}

// open returns a reader of the input from its first byte, and what releases
// it. The descriptor is read with ReadAt, so its offset is never used.
func (in input) open() (io.ReadSeeker, func(), error) {
	if in.f == nil {
		return nil, nil, errors.New("the input descriptor is not attached")
	}
	return io.NewSectionReader(in.f, 0, math.MaxInt64), func() {}, nil
}

// openInputFile opens the file at path for reading without blocking, and
// without making a terminal the process's controlling one.
func openInputFile(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|unix.O_NONBLOCK|unix.O_NOCTTY, 0)
}

// inputFDArg matches the descriptor paths of the inputs inside an argument.
var inputFDArg = regexp.MustCompile(`/dev/fd/(\d+)`)

// requireInput refuses arguments that name an input descriptor the run does
// not hand the tool, which would otherwise read whatever descriptor that
// happens to be.
func requireInput(inputs []*os.File, args []string) error {
	for _, a := range args {
		for _, m := range inputFDArg.FindAllStringSubmatch(a, -1) {
			if n, err := strconv.Atoi(m[1]); err != nil || (n >= firstInputFD && n-firstInputFD >= len(inputs)) {
				if len(inputs) == 0 {
					return fmt.Errorf("argument %q names an input descriptor but the run has no input", a)
				}
				return fmt.Errorf("argument %q names an input descriptor beyond the run's %d inputs", a, len(inputs))
			}
		}
	}
	return nil
}
