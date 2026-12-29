//go:build !windows

package api

import (
	"os"
	"path/filepath"
)

func finalPathFromFile(f *os.File) (string, error) {
	rp, err := filepath.EvalSymlinks(f.Name())
	if err != nil {
		return "", err
	}
	return filepath.Clean(rp), nil
}
