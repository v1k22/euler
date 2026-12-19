//go:build !windows

package chatgpt

import (
	"errors"
	"os"
)

func secureDir(dir string) error {
	st, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !st.IsDir() || st.Mode().Perm()&0o077 != 0 {
		return errors.New("ChatGPT credential directory must be private (0700) and not a symlink")
	}
	return nil
}

func protect(b []byte) ([]byte, error)   { return b, nil }
func unprotect(b []byte) ([]byte, error) { return b, nil }
