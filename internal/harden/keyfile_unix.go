//go:build linux || darwin

package harden

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

// sshd's StrictModes rejects writable or untrusted paths. Bound reads even if
// an account has replaced its key file with a pipe or a very large file.
func readLocalKeys(name, home string, uid int) ([]byte, error) {
	f, err := os.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("invalid public key file")
	}
	current := name
	for {
		owner := info.Sys().(*syscall.Stat_t).Uid
		if info.Mode().Perm()&0022 != 0 || (owner != 0 && int(owner) != uid) {
			return nil, fmt.Errorf("unsafe public key permissions")
		}
		if current == home || current == "/" {
			break
		}
		current = filepath.Dir(current)
		info, err = os.Lstat(current)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("invalid public key directory")
		}
	}
	const limit = 1 << 20
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if len(data) > limit {
		return nil, fmt.Errorf("public key file too large")
	}
	return data, err
}
