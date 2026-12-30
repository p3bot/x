package skill

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// copyKind classifies what a skill directory <root>/<id> holds.
type copyKind int

const (
	noEntry     copyKind = iota // nothing at <root>/<id>
	bareDir                     // a real directory without a SKILL.md entry
	ownedCopy                   // a copy this skill owns
	foreignCopy                 // an entry this skill must not replace or remove
)

// copyState is the result of inspect. For foreignCopy, path names the entry
// that reason describes. For ownedCopy, data is the SKILL.md contents.
type copyState struct {
	kind   copyKind
	path   string
	reason string
	data   []byte
	// alone reports that SKILL.md is the directory's only entry.
	alone bool
	// unreadable reports that inspect's error came from reading SKILL.md.
	// Unlike a directory that cannot be read, that says nothing about whether
	// the root accepts writes.
	unreadable bool
}

// inspectExisting is inspect for List and Uninstall, which look for copies
// already there: a dir whose path runs through a file holds none. Install uses
// inspect, because it must refuse such a root before it writes any other.
func (s Skill) inspectExisting(dir string) (copyState, error) {
	st, err := s.inspect(dir)
	if errors.Is(err, syscall.ENOTDIR) {
		return copyState{kind: noEntry}, nil
	}
	return st, err
}

// inspect applies the ownership rule to dir, the skill directory <root>/<id>:
// a copy is owned when dir is a real directory, not a symbolic link, holding a
// regular SKILL.md whose frontmatter name is the skill id. Install, List, and
// Uninstall all decide ownership here, so they never disagree. It never
// follows a link at dir or at SKILL.md.
func (s Skill) inspect(dir string) (copyState, error) {
	info, err := os.Lstat(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return copyState{kind: noEntry}, nil
	case err != nil:
		return copyState{}, err
	case info.Mode()&fs.ModeSymlink != 0:
		// A link, live or dangling, leads outside the root, where writing or
		// removing would bypass the claims on the root that holds it.
		return copyState{kind: foreignCopy, path: dir, reason: "symbolic link, not a directory"}, nil
	case !info.IsDir():
		return copyState{kind: foreignCopy, path: dir, reason: "not a directory"}, nil
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		return copyState{}, err
	}
	var entry fs.DirEntry
	for _, e := range entries {
		if e.Name() == FileName {
			entry = e
		}
	}
	switch {
	case entry == nil:
		return copyState{kind: bareDir}, nil
	case !entry.Type().IsRegular():
		return copyState{kind: foreignCopy, path: dir, reason: FileName + " is not a regular file"}, nil
	}

	file := filepath.Join(dir, FileName)
	data, err := os.ReadFile(file)
	if err != nil {
		return copyState{unreadable: true}, err
	}
	st := copyState{path: file, alone: len(entries) == 1}
	name, err := frontmatterName(data)
	switch {
	case err != nil:
		st.kind, st.reason = foreignCopy, "unreadable "+err.Error()
	case name != s.id:
		st.kind, st.reason = foreignCopy, fmt.Sprintf("frontmatter name is %q, not %q", name, s.id)
	default:
		st.kind, st.data = ownedCopy, data
	}
	return st, nil
}
