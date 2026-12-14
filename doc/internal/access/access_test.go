package access

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestAccess(t *testing.T) {
	if runtime.GOOS == "windows" || os.Getuid() == 0 {
		t.Skip("needs file modes that stop a write")
	}
	root := t.TempDir()
	create := func(name string, isDir bool, mode os.FileMode) string {
		t.Helper()
		p := filepath.Join(root, name)
		var err error
		if isDir {
			err = os.Mkdir(p, 0o700)
		} else {
			err = os.WriteFile(p, []byte("x"), 0o600)
		}
		if err == nil {
			err = os.Chmod(p, mode)
		}
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(p, 0o700) })
		return p
	}
	open, closed := create("open", true, 0o700), create("closed", true, 0o500)
	for _, tc := range []struct {
		name  string
		check func(string) error
		path  string
		ok    bool
	}{
		{"writable file", File, create("rw", false, 0o600), true},
		{"read-only file", File, create("ro", false, 0o400), false},
		{"write-only file", File, create("wo", false, 0o200), false},
		{"directory as a file", File, open, false},
		{"missing file", File, filepath.Join(open, "none"), false},
		{"writable directory", Dir, open, true},
		{"read-only directory", Dir, closed, false},
		{"directory that cannot be searched", Dir, create("flat", true, 0o600), false},
		{"file as a directory", Dir, filepath.Join(root, "rw"), false},
		{"missing directory", Dir, filepath.Join(open, "none"), false},
	} {
		if err := tc.check(tc.path); (err == nil) != tc.ok {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}

func TestExisting(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]string{
		file:                              file,
		filepath.Join(root, "a", "b"):     root,
		filepath.Join(file, "under", "a"): file,
	} {
		if got := Existing(p); got != want {
			t.Errorf("Existing(%s) = %s, want %s", p, got, want)
		}
	}
}
