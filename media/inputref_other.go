//go:build !linux

package media

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
)

// inputRef is how a tool names the input at path. /dev/fd/N duplicates the
// descriptor here, and a duplicate shares its offset, which parallel tool
// runs cannot share; so a tool is given an extensionless link in dir to the
// path, and the descriptor guards only what Go reads.
func inputRef(dir, path string) (string, error) {
	link := filepath.Join(dir, "input")
	if err := os.Symlink(path, link); err != nil {
		return "", err
	}
	return link, nil
}

// inputRefAt is inputRef for the id'th input of a call that has several, which
// keeps its link for the runs that read it again.
func inputRefAt(dir string, pos, id int, path string) (string, error) {
	link := filepath.Join(dir, "input-"+strconv.Itoa(id))
	if err := os.Symlink(path, link); err != nil && !errors.Is(err, fs.ErrExist) {
		return "", err
	}
	return link, nil
}
