// Package benchpath resolves paths before benchmark subprocesses change directories.
package benchpath

import (
	"os"
	"path/filepath"
)

// Resolve returns the physical absolute path of an existing file or directory.
func Resolve(path string) (string, error) {
	// Resolve symlinks in both PWD and the argument before cleaning any "..".
	if !filepath.IsAbs(path) {
		cwd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		path = cwd + string(os.PathSeparator) + path
	}
	return filepath.EvalSymlinks(path)
}

// MkdirTemp resolves TMPDIR before callers join paths beneath it.
func MkdirTemp(pattern string) (string, error) {
	dir, err := Resolve(os.TempDir())
	if err != nil {
		return "", err
	}
	return os.MkdirTemp(dir, pattern)
}
