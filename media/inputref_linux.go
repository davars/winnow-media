//go:build linux

package media

// inputRef is how a tool names the input a runner hands it on descriptor 3.
func inputRef(dir, path string) (string, error) { return inputFDPath, nil }

// inputRefAt is how a tool names the input that is the pos'th a run hands it,
// and the id'th of its call.
func inputRefAt(dir string, pos, id int, path string) (string, error) {
	return inputFDPathAt(pos), nil
}
