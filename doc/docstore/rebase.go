package docstore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/p3bot/x/clikit/atomicfile"
	"github.com/p3bot/x/clikit/xdg"
	"github.com/p3bot/x/git/gitcli"
)

// Rebase is how a refused checkin brought its checkout up to the head.
type Rebase struct {
	// Head is the commit the checkout is now based on.
	Head string
	// Renamed reports that the head renamed the document, and the checkout's
	// file with it.
	Renamed bool
	// Conflicts are the files whose changes could not be combined, by filename.
	Conflicts []string
	// HeadCopies are the paths of the head's version of each conflicting binary
	// file, which the checkout does not hold. They are for reading only.
	HeadCopies []string
	// RowConflicts are the staged metadata fields that the head gave another
	// value. They stay staged, and the next checkin commits them.
	RowConflicts []FieldConflict
}

// rebase combines the edit with what the head changed since base, moves the
// checkout to that head, and returns why nothing was committed: REBASED or
// CONFLICTED. The caller holds the repository's lock.
//
// Every result is computed and staged, and the record says what is to be done,
// before any file of the checkout changes. A rebase that dies before that is run
// again from the old base over untouched files. One that dies after it is
// finished by applyRebase, so no file is ever merged twice.
func (s *Stores) rebase(ctx context.Context, c *committer, head string, now, base fileSet, baseData map[string][]byte) error {
	co := c.co
	headData, err := s.repo(co.st).contents(ctx, now)
	if err != nil {
		return err
	}
	var conflicts []string
	// A name that differs only in the checkout is one its holder gave an
	// unregistered document, which the first checkin commits.
	body := c.body
	if co.rec.Kind == kindNew || now[bodyKey].path != co.rec.Path {
		body = path.Base(now[bodyKey].path)
	}
	filename := func(key string) string {
		if key == bodyKey {
			return body
		}
		return key
	}
	keys := map[string]bool{}
	for _, side := range []map[string][]byte{c.files, baseData, headData} {
		for key := range side {
			keys[key] = true
		}
	}
	write := map[string][]byte{}
	copies := map[string][]byte{}
	var remove []string
	for _, key := range sortedKeys(keys) {
		mine, held := c.files[key]
		was, based := baseData[key]
		theirs, there := headData[key]
		switch {
		case based == there && (!based || base[key].blob == now[key].blob):
			// Only the checkout can have changed it.
		case held == based && bytes.Equal(mine, was):
			if there {
				write[key] = theirs
			} else {
				remove = append(remove, key)
			}
		case held == there && bytes.Equal(mine, theirs):
		case !there:
			conflicts = append(conflicts, filename(key))
		case !held:
			write[key] = theirs
			conflicts = append(conflicts, filename(key))
		case isBinary(mine) || isBinary(was) || isBinary(theirs):
			copies[key] = theirs
			conflicts = append(conflicts, filename(key))
		default:
			merged, clean, err := s.merge(ctx, co.st, mine, was, theirs)
			if err != nil {
				return fmt.Errorf("merge %s: %w", filename(key), err)
			}
			write[key] = merged
			if !clean {
				conflicts = append(conflicts, filename(key))
			}
		}
	}

	staged := s.layout.stagedDir(co.st.Key, co.rec.name())
	// What is there was left by a rebase that died before recording it.
	if err := os.RemoveAll(staged); err != nil {
		return fmt.Errorf("docstore: clear staged rebase: %w", err)
	}
	if err := xdg.Ensure(staged); err != nil {
		return fmt.Errorf("docstore: %w", err)
	}
	p := &pendingRebase{Head: head, HeadDir: co.st.Directory, Path: now[bodyKey].path, Kind: co.rec.Kind}
	if p.Kind != kindConfig && (p.Kind == kindNew || p.Path != co.rec.Path) {
		p.Kind = kindDocument
	}
	if body != c.body {
		p.From, p.To = c.body, body
	}
	for _, key := range sortedKeys(copies) {
		if err := s.writeCopy(filepath.Join(s.readsDirOf(co), filename(key)), copies[key], 0o600); err != nil {
			return err
		}
		p.HeadCopies = append(p.HeadCopies, filename(key))
	}
	changed := slices.Concat(sortedKeys(write), remove)
	slices.Sort(changed)
	for _, key := range changed {
		f := rebaseFile{Name: c.filename(key)}
		if mine, held := c.files[key]; held {
			f.Before = contentHash(mine)
		}
		if data, ok := write[key]; ok {
			f.After = contentHash(data)
			if err := atomicfile.Write(filepath.Join(staged, f.Name), data, 0o600); err != nil {
				return fmt.Errorf("docstore: stage rebase: %w", err)
			}
		}
		p.Files = append(p.Files, f)
	}
	p.Conflicts = conflicts
	if err := s.save(co, func(rec *record) { rec.Pending = p }); err != nil {
		return err
	}
	s.rebaseStep()
	out, err := s.applyRebase(ctx, co)
	if out == nil {
		return err
	}
	c.out.CheckoutInfo, c.out.Rebase = co.info(), out
	return join(s.errRebased(co, *out), err)
}

// finishRebase applies the rebase that a process died in, and returns it, or nil
// when the checkout has none pending. A rebase beside an error is as applyRebase
// returns it. The caller holds the repository's lock.
func (s *Stores) finishRebase(ctx context.Context, co *checkout) (*Rebase, error) {
	rec, err := s.readRecord(co.st.Key, co.rec.name())
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, nil
	case err != nil:
		return nil, err
	case rec.Pending == nil:
		return nil, nil
	}
	co.rec = rec
	if !present(co.dir) {
		return nil, s.errDocumentMissing(co)
	}
	return s.applyRebase(ctx, co)
}

// applyRebase makes the checkout what its pending rebase says, and then moves
// its record to the new base. Every step can be repeated. A file that is neither
// as the rebase found it nor as it leaves it was edited since, so it is kept,
// and the rebased version is copied out for reading. The caller holds the
// repository's lock.
//
// A rebase returned beside an error is one that the record already holds, and
// only what follows failed. No later call finds its conflicts again, so the
// caller must report it. With an error alone the rebase is still pending.
func (s *Stores) applyRebase(ctx context.Context, co *checkout) (*Rebase, error) {
	p := co.rec.Pending
	staged := s.layout.stagedDir(co.st.Key, co.rec.name())
	reads := s.readsDirOf(co)
	out := &Rebase{Head: p.Head, Renamed: p.From != "", Conflicts: slices.Clone(p.Conflicts)}
	for _, name := range p.HeadCopies {
		out.HeadCopies = append(out.HeadCopies, filepath.Join(reads, name))
	}
	for _, f := range p.Files {
		// The body is under its new name once it has been renamed.
		at, final := f.Name, f.Name
		if p.From != "" && f.Name == p.From {
			final = p.To
			if !present(filepath.Join(co.dir, p.From)) && present(filepath.Join(co.dir, p.To)) {
				at = p.To
			}
		}
		file := filepath.Join(co.dir, at)
		current, err := fileHash(file)
		if err != nil {
			return nil, fmt.Errorf("docstore: rebase checkout: %w", err)
		}
		edited := current != f.Before && current != f.After
		var data []byte
		if f.After != "" && current != f.After {
			if data, err = os.ReadFile(filepath.Join(staged, f.Name)); err != nil {
				return nil, fmt.Errorf("docstore: read staged rebase: %w", err)
			}
		}
		switch {
		case current == f.After:
		case edited:
			if !slices.Contains(out.Conflicts, final) {
				out.Conflicts = append(out.Conflicts, final)
			}
			if f.After != "" {
				dest := filepath.Join(reads, final)
				if err := s.writeCopy(dest, data, 0o600); err != nil {
					return nil, err
				}
				if !slices.Contains(out.HeadCopies, dest) {
					out.HeadCopies = append(out.HeadCopies, dest)
				}
			}
		case f.After == "":
			if err := removeFile(file); err != nil {
				return nil, s.agentErr(co.dir, fmt.Errorf("docstore: rebase checkout: %w", err))
			}
		default:
			if err := atomicfile.Write(file, data, s.mode(co.rec)); err != nil {
				return nil, s.agentErr(co.dir, fmt.Errorf("docstore: rebase checkout: %w", err))
			}
		}
		s.rebaseStep()
	}
	if p.From != "" {
		from, to := filepath.Join(co.dir, p.From), filepath.Join(co.dir, p.To)
		if present(from) && !present(to) {
			if err := os.Rename(from, to); err != nil {
				return nil, s.agentErr(co.dir, fmt.Errorf("docstore: rebase checkout: %w", err))
			}
		}
		s.rebaseStep()
	}
	old := co.rec
	row := record{ID: old.ID, stagedState: stagedState{RowBase: p.Head, RowBaseDir: p.HeadDir}}
	if old.StagedRow != "" {
		row = old
		base, staged, err := s.stagedRows(ctx, co.st, old)
		if err != nil {
			return nil, err
		}
		if out.RowConflicts, err = s.rebaseRow(ctx, co.st, &row, p.head(), base, staged); err != nil {
			return nil, err
		}
	}
	err := s.save(co, func(rec *record) {
		rec.Base, rec.BaseDir = p.Head, p.HeadDir
		rec.Path, rec.Kind, rec.Pending = p.Path, p.Kind, nil
		rec.stagedState = row.stagedState
	})
	if !replaced(err) {
		return nil, err
	}
	if err != nil {
		return out, err
	}
	if err := s.dropOldClaims(co, old); err != nil {
		return out, err
	}
	if err := os.RemoveAll(staged); err != nil {
		return out, fmt.Errorf("docstore: remove staged rebase: %w", err)
	}
	return out, nil
}

// readsDirOf is where the head's versions of a checkout's files are copied.
func (s *Stores) readsDirOf(co *checkout) string {
	return filepath.Join(s.layout.readsDir(co.st.Key), co.rec.subject())
}

// contentHash is never empty, which stands for no file.
func contentHash(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func fileHash(file string) (string, error) {
	data, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return contentHash(data), nil
}

func present(file string) bool {
	_, err := os.Lstat(file)
	return err == nil
}

func (s *Stores) errRebased(co *checkout, r Rebase) error {
	v := s.settings.Vocabulary
	var details [][2]string
	if len(r.Conflicts) > 0 {
		details = append(details, [2]string{"files", strings.Join(r.Conflicts, ",")})
	}
	if r.Renamed {
		details = append(details, [2]string{"path", co.file()})
	}
	details = append(details, conflictDetails(r.RowConflicts)...)
	row := ""
	if len(r.RowConflicts) > 0 {
		row = v.rowConflictFix(co.label()) + "; "
	}
	changed := co.label() + " changed at the head since it was checked out, so nothing was committed; "
	if len(r.Conflicts) == 0 {
		return CodeRebased.New(changed+"the checkout now holds both changes", row+v.reviewFix(co.file())).WithDetails(details...)
	}
	fix := "settle each conflicting file: edit a text file to remove its conflict markers, and keep, replace, or delete any other"
	if len(r.HeadCopies) > 0 {
		fix += " (the head's version is at " + strings.Join(r.HeadCopies, ", ") + ")"
	}
	return CodeConflicted.New(changed+"the checkout holds both changes, with conflicts in "+strings.Join(r.Conflicts, ", "),
		fix+"; "+row+"then "+v.reviewFix(co.file())).WithDetails(details...)
}

// isBinary is git's test, which git merge-file refuses a file by.
func isBinary(data []byte) bool {
	return bytes.IndexByte(data[:min(len(data), 8000)], 0) >= 0
}

// merge applies to mine what theirs changed since base, and reports whether the
// two never touched the same lines. Where they did, the result holds both
// between conflict markers.
func (s *Stores) merge(ctx context.Context, st Store, mine, base, theirs []byte) (merged []byte, clean bool, err error) {
	err = s.withScratch(st.Key, func(dir string) error {
		files := []string{filepath.Join(dir, "mine"), filepath.Join(dir, "base"), filepath.Join(dir, "theirs")}
		for i, data := range [][]byte{mine, base, theirs} {
			if err := os.WriteFile(files[i], data, 0o600); err != nil {
				return err
			}
		}
		r := s.repo(st)
		_, err := r.git.Run(ctx, gitcli.Command{Dir: r.dir, Args: append([]string{
			"merge-file", "--quiet", "-L", mineLabel, "-L", baseLabel, "-L", headLabel}, files...)})
		// git exits with the number of conflicts, up to 127, and higher for a
		// failure.
		exit, exited := errors.AsType[*gitcli.ExitError](err)
		if clean = err == nil; !clean && (!exited || exit.ExitCode > 127) {
			return err
		}
		merged, err = os.ReadFile(files[0])
		return err
	})
	return merged, clean, err
}
