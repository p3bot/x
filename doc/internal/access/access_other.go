//go:build !linux && !darwin

package access

import (
	"errors"
	"io/fs"
	"os"
)

// file reports only a refusal for lack of permission: any other failure, such
// as a file that another process has locked, says nothing of this user's access.
func file(p string) error {
	f, err := os.OpenFile(p, os.O_RDWR, 0)
	if errors.Is(err, fs.ErrPermission) {
		return err
	}
	if err != nil {
		return nil
	}
	return f.Close()
}

// dir has nothing to ask: only a write would tell, and a check writes nothing.
func dir(string) error { return nil }
