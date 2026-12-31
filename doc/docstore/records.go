package docstore

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/p3bot/x/clikit/atomicfile"
	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/clikit/xdg"
	"github.com/p3bot/x/doc/docaddress"
	"github.com/p3bot/x/doc/docformat"
	"github.com/p3bot/x/git/githost"
)

// checkoutKind is what a checkout edits.
type checkoutKind string

const (
	// kindDocument is a document that its base commit holds under its id.
	kindDocument checkoutKind = "document"
	// kindNew is a document that was never committed.
	kindNew checkoutKind = "new"
	// kindUnregistered is a file its base commit holds with no id. The checkout
	// minted one, which its first checkin gives the file.
	kindUnregistered checkoutKind = "unregistered"
	kindConfig       checkoutKind = "config"
)

const (
	recordExt = ".json"
	// configSubject stands where a document's id does in the path of a config
	// checkout. Its dot keeps it from being one.
	configSubject = ".config"
	configClaim   = "config"
)

// record is a checkout's state, kept from its start until it ends. Its file is
// replaced whole, and only under the lock of the store's repository.
type record struct {
	Kind checkoutKind `json:"kind"`
	// ID is empty for a config checkout.
	ID      string    `json:"id,omitempty"`
	Ckid    string    `json:"ckid"`
	Started time.Time `json:"started"`
	// Path is the file being edited, relative to the store's directory, as Base holds
	// it, or as a new document was first named.
	Path string `json:"path"`
	// Base is the commit the copy was made from. It is recorded once the copy is
	// whole, so a checkout with none never finished starting.
	Base string `json:"base,omitempty"`
	// BaseDir is the store's directory in Base, which is empty with it.
	BaseDir string `json:"base_dir,omitempty"`
	// Token is the fencing token of the checkout's lock, or empty with no lock.
	Token string `json:"token,omitempty"`
	stagedState
	// Pending is a rebase that has begun to change the checkout's files.
	Pending *pendingRebase `json:"pending,omitempty"`
}

// stagedState is what a checkout has staged of its document's row. A save
// replaces it whole, so that its parts never disagree.
type stagedState struct {
	// RowBase is the commit whose row StagedRow was made from, or, with nothing
	// staged, the next change is made from. It never moves back.
	RowBase string `json:"row_base,omitempty"`
	// RowBaseDir is the store's directory in RowBase, which is empty with it.
	RowBaseDir string `json:"row_base_dir,omitempty"`
	// StagedRow is the whole row file to write at checkin, or empty.
	StagedRow string `json:"staged_row,omitempty"`
	// StagedFields is the fields that StagedRow changed from the row it was made
	// from, sorted. A record that state version 3 staged has none.
	StagedFields []string `json:"staged_fields,omitempty"`
}

// pendingRebase is what a rebase has still to do. The new contents of its files
// are staged under the store's records.
type pendingRebase struct {
	// Head, HeadDir, Path, and Kind are the record's once it is done, the first two
	// as its Base and BaseDir.
	Head    string       `json:"head"`
	HeadDir string       `json:"head_dir"`
	Path    string       `json:"path"`
	Kind    checkoutKind `json:"kind"`
	// From and To are the body's filenames when the head renamed it.
	From  string       `json:"from,omitempty"`
	To    string       `json:"to,omitempty"`
	Files []rebaseFile `json:"files,omitempty"`
	// Conflicts and HeadCopies are filenames, as Rebase reports them.
	Conflicts  []string `json:"conflicts,omitempty"`
	HeadCopies []string `json:"head_copies,omitempty"`
}

// rebaseFile is a file that a rebase writes or removes, by the hashes of its
// content before and after. An empty hash is no file.
type rebaseFile struct {
	// Name is the filename before any rename.
	Name   string `json:"name"`
	Before string `json:"before,omitempty"`
	After  string `json:"after,omitempty"`
}

// base, rowBase, and head are the commits that a checkout remembers, each with the
// store's directory there. One that is not recorded is the zero point.
func (r record) base() point { return point{r.Base, r.BaseDir} }

func (s stagedState) rowBase() point { return point{s.RowBase, s.RowBaseDir} }

func (p *pendingRebase) head() point { return point{p.Head, p.HeadDir} }

// checkPoint refuses a commit with no directory, or a directory with no commit.
func checkPoint(at point) error {
	if at == (point{}) {
		return nil
	}
	if err := githost.ValidateObjectID(at.commit); err != nil {
		return err
	}
	if err := checkDirectory(at.dir); err != nil {
		return fmt.Errorf("the store's directory in commit %s: %w", at.commit, err)
	}
	return nil
}

func (p *pendingRebase) validate() error {
	if p.head() == (point{}) {
		return errors.New("a rebase has no commit")
	}
	if err := checkPoint(p.head()); err != nil {
		return err
	}
	if !filepath.IsLocal(filepath.FromSlash(p.Path)) {
		return fmt.Errorf("%q is not a path in the store", p.Path)
	}
	switch p.Kind {
	case kindDocument, kindNew, kindUnregistered, kindConfig:
	default:
		return fmt.Errorf("unknown kind %q", p.Kind)
	}
	if (p.From == "") != (p.To == "") {
		return errors.New("a rename needs both filenames")
	}
	names := slices.Concat(p.HeadCopies, []string{p.From, p.To})
	for _, f := range p.Files {
		if f.Name == "" {
			return errors.New("a file of a rebase has no name")
		}
		names = append(names, f.Name)
	}
	for _, name := range names {
		if name != "" && (name != filepath.Base(name) || !filepath.IsLocal(name)) {
			return fmt.Errorf("%q is not a filename", name)
		}
	}
	return nil
}

// subject is the checkout's directory above its ckid.
func (r record) subject() string {
	if r.Kind == kindConfig {
		return configSubject
	}
	return r.ID
}

// ext is the extension of the store's documents, as the checkout was made with.
// It means nothing for a config checkout.
func (r record) ext() docformat.Extension { return extOf(r.Path) }

func (r record) name() string { return strings.TrimPrefix(r.subject(), ".") + "-" + r.Ckid }

// claims are the claims the checkout holds while it is live. An unregistered
// document is found by its path until it is committed, and by the minted id as
// soon as it is, so its checkout holds both.
func (r record) claims() []string {
	switch r.Kind {
	case kindConfig:
		return []string{configClaim}
	case kindUnregistered:
		return []string{pathClaim(r.Path), r.ID}
	case kindDocument, kindNew:
	}
	return []string{r.ID}
}

// pathClaim hashes the path, as a claim's name is one path segment and some
// filesystems fold case.
func pathClaim(p string) string {
	sum := sha256.Sum256([]byte(p))
	return "path-" + hex.EncodeToString(sum[:])
}

func (r record) validate() error {
	switch r.Kind {
	case kindDocument, kindNew, kindUnregistered:
		if !docaddress.IsID(r.ID) {
			return fmt.Errorf("%q is not a document id", r.ID)
		}
	case kindConfig:
		if r.ID != "" {
			return errors.New("a config checkout has no document id")
		}
	default:
		return fmt.Errorf("unknown kind %q", r.Kind)
	}
	if !docaddress.IsCkid(r.Ckid) {
		return fmt.Errorf("%q is not a checkout id", r.Ckid)
	}
	// JSON would alter a path that is not UTF-8.
	if !utf8.ValidString(r.Path) || !filepath.IsLocal(filepath.FromSlash(r.Path)) {
		return fmt.Errorf("%q is not a path in the store", r.Path)
	}
	for _, at := range []point{r.base(), r.rowBase()} {
		if err := checkPoint(at); err != nil {
			return err
		}
	}
	if r.Token != "" {
		if err := githost.ValidateObjectID(r.Token); err != nil {
			return err
		}
	}
	if r.Pending != nil {
		return r.Pending.validate()
	}
	return nil
}

func encodeRecord(r record) ([]byte, error) {
	if err := r.validate(); err != nil {
		return nil, fmt.Errorf("docstore: encode checkout record: %w", err)
	}
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("docstore: encode checkout record: %w", err)
	}
	return append(b, '\n'), nil
}

// fillDirectories gives each commit that r remembers without a directory the
// directory dir, as the state format step does for a record from before it.
func (r *record) fillDirectories(dir string) {
	fill := func(commit string, to *string) {
		if commit != "" && *to == "" {
			*to = dir
		}
	}
	fill(r.Base, &r.BaseDir)
	fill(r.RowBase, &r.RowBaseDir)
	if r.Pending != nil {
		fill(r.Pending.Head, &r.Pending.HeadDir)
	}
}

// readRecord returns an error matching fs.ErrNotExist for a checkout that has
// ended.
func (s *Stores) readRecord(key, name string) (record, error) {
	file := s.layout.recordFile(key, name)
	b, err := os.ReadFile(file)
	if err != nil {
		return record{}, fmt.Errorf("docstore: read checkout record: %w", err)
	}
	var r record
	if err = json.Unmarshal(b, &r); err == nil {
		r.fillDirectories(s.formerDirs[key])
		err = r.validate()
	}
	if err == nil && r.name() != name {
		err = fmt.Errorf("it is the record of %s", r.name())
	}
	if err != nil {
		return record{}, fmt.Errorf("docstore: the checkout record %s is not valid: %w", file, err)
	}
	return r, nil
}

// records returns the store's checkouts, oldest first.
func (s *Stores) records(key string) ([]record, error) {
	out, bad := s.readRecords(key)
	if len(bad) > 0 {
		return nil, bad[0]
	}
	return out, nil
}

// readRecords returns the checkouts of the store whose records can be read,
// oldest first, and why each other cannot.
func (s *Stores) readRecords(key string) (out []record, bad []error) {
	entries, err := os.ReadDir(s.layout.checkoutsDir(key))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, []error{fmt.Errorf("docstore: read checkout records: %w", err)}
	}
	for _, e := range entries {
		name, ok := strings.CutSuffix(e.Name(), recordExt)
		if !ok {
			continue
		}
		r, err := s.readRecord(key, name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			bad = append(bad, err)
			continue
		}
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b record) int {
		return cmp.Or(a.Started.Compare(b.Started), strings.Compare(a.name(), b.name()))
	})
	return out, bad
}

// claimant returns the checkout that holds a claim, or nil.
func (s *Stores) claimant(key, claim string) (*record, error) {
	b, err := os.ReadFile(s.layout.claimFile(key, claim))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("docstore: read checkout claim: %w", err)
	}
	r, err := s.readRecord(key, strings.TrimSpace(string(b)))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// checkout is an open checkout. Its record keeps the store registered.
type checkout struct {
	settings StoreSettings
	st       Store
	rec      record
	// dir holds the copy.
	dir string
	// kind is the store's kind, for a document checkout opened to be edited.
	kind docformat.StoreKind
}

func (s *Stores) checkout(reg registry, st Store, rec record) *checkout {
	return &checkout{settings: reg.settings(st.Key), st: st, rec: rec, dir: s.layout.copyDir(st.Key, rec)}
}

// label names the checkout's subject in messages, and its lock: its address, or
// the id of a document that has none yet.
func (co *checkout) label() string { return subjectLabel(co.st, co.rec) }

func subjectLabel(st Store, rec record) string {
	switch rec.Kind {
	case kindConfig:
		return st.AddressName + ":" + configSubject
	case kindNew:
		return rec.ID
	case kindDocument, kindUnregistered:
	}
	if a := fileAddress(st, rec.Path); a != (docaddress.Address{}) {
		return a.String()
	}
	return rec.ID
}

// fileAddress returns the address of a document's file, or the zero Address
// when it has none.
func fileAddress(st Store, file string) docaddress.Address {
	name := extOf(file).Stem(path.Base(file))
	if c := extOf(file).Classify(file); c.Class == docformat.ClassDocument {
		name = c.Name
	}
	return address(st, path.Join(path.Dir(file), name))
}

// save replaces the record with what change makes of it. An error for which
// replaced is true came after that. The caller holds the repository's lock.
func (s *Stores) save(co *checkout, change func(*record)) error {
	rec, err := s.readRecord(co.st.Key, co.rec.name())
	if errors.Is(err, fs.ErrNotExist) {
		return s.errEnded(co.dir)
	}
	if err != nil {
		return err
	}
	change(&rec)
	b, err := encodeRecord(rec)
	if err != nil {
		return err
	}
	err = atomicfile.Write(s.layout.recordFile(co.st.Key, rec.name()), b, 0o600)
	if replaced(err) {
		co.rec = rec
	}
	if err != nil {
		return fmt.Errorf("docstore: write checkout record: %w", err)
	}
	return nil
}

// replaced reports whether a save that returned err put the new record in place,
// even if a crash may still lose it.
func replaced(err error) bool { return err == nil || errors.Is(err, atomicfile.ErrNotDurable) }

// unmoved reports a checkout that another command ended or changed since it was
// opened, whose files then cannot be judged by the record this command read. A
// pending rebase is finished first. The caller holds the repository's lock.
func (s *Stores) unmoved(co *checkout) error {
	rec, err := s.readRecord(co.st.Key, co.rec.name())
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return s.errEnded(co.dir)
	case err != nil:
		return err
	case !rec.Started.Equal(co.rec.Started) || rec.Base != co.rec.Base || rec.StagedRow != co.rec.StagedRow || rec.RowBase != co.rec.RowBase ||
		rec.Token != co.rec.Token || rec.Pending != nil:
		// What the error says was kept is what the checkout has now.
		co.rec = rec
		return fault.CodeConflict.New(fmt.Sprintf("another command changed the checkout at %s meanwhile", co.dir), "run the command again")
	}
	return nil
}

// errCheckoutEnded is the cause of errEnded's error, which kept reads: an
// ended checkout left nothing in place.
var errCheckoutEnded = errors.New("the checkout has ended")

func (s *Stores) errEnded(p string) error {
	return fault.CodeNotFound.New(fmt.Sprintf("there is no checkout at %s", p),
		command(s.settings.Vocabulary.Checkouts, "list the checkouts")+" for the paths of this machine's checkouts").WithCause(errCheckoutEnded)
}

// openCheckout finds the checkout that p, any path in its directory, names.
func (s *Stores) openCheckout(ctx context.Context, p string) (*checkout, error) {
	if !filepath.IsAbs(p) {
		return nil, invalidArgument(fmt.Sprintf("%q is not the absolute path of a checkout", p),
			command(s.settings.Vocabulary.Checkouts, "list the checkouts")+" for the paths of this machine's checkouts")
	}
	reg, err := s.loadRegistry(ctx)
	if err != nil {
		return nil, err
	}
	key, name, ok := s.checkoutAt(p)
	if !ok || !reg.has(key) {
		return nil, s.errEnded(p)
	}
	rec, err := s.readRecord(key, name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, s.errEnded(p)
	}
	if err != nil {
		return nil, err
	}
	s.opened()
	return s.checkout(reg, reg.byKey(key), rec), nil
}

// checkoutAt reads a store key and a record name from a path in a checkout's
// directory. The path may reach the agent root through symlinks.
func (s *Stores) checkoutAt(p string) (key, name string, ok bool) {
	root := s.layout.copiesRoot()
	for _, try := range [][2]string{{root, p}, {resolveExisting(root), resolveExisting(p)}} {
		rel, err := filepath.Rel(try[0], try[1])
		if err != nil || !filepath.IsLocal(rel) {
			continue
		}
		seg := strings.Split(filepath.ToSlash(rel), "/")
		if len(seg) < 3 || !docaddress.IsCkid(seg[2]) || (seg[1] != configSubject && !docaddress.IsID(seg[1])) {
			continue
		}
		return seg[0], strings.TrimPrefix(seg[1], ".") + "-" + seg[2], true
	}
	return "", "", false
}

// resolveExisting resolves the symlinks in the part of p that exists. The rest
// may be gone, such as a file a rebase renamed.
func resolveExisting(p string) string {
	p = filepath.Clean(p)
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		return resolved
	}
	parent := filepath.Dir(p)
	if parent == p {
		return p
	}
	return filepath.Join(resolveExisting(parent), filepath.Base(p))
}

// file is the path of the checkout's document or config file, or its directory
// while there may be none.
func (co *checkout) file() string {
	file, _, _ := co.locate()
	return file
}

// locate returns file's path, and whether a checkout that finished starting has
// no such file. left then names what its directory still holds, which can be the
// document under a name that is not its own. A failure to look is not a missing
// file. Unless the caller holds the repository's lock, the checkout may be ending,
// which removes its record last.
func (co *checkout) locate() (file string, missing bool, left []string) {
	if co.rec.Base == "" {
		return co.dir, false, nil
	}
	file = filepath.Join(co.dir, path.Base(co.rec.Path))
	if _, err := os.Lstat(file); !errors.Is(err, fs.ErrNotExist) {
		return file, false, nil
	}
	// The holder, or a pending rebase, may have renamed the document.
	entries, err := os.ReadDir(co.dir)
	if err != nil {
		return file, errors.Is(err, fs.ErrNotExist), nil
	}
	for _, e := range entries {
		if c := co.rec.ext().Classify(e.Name()); c.Class == docformat.ClassDocument && c.ID == co.rec.ID {
			return filepath.Join(co.dir, e.Name()), false, nil
		}
		left = append(left, e.Name())
	}
	return file, true, left
}

// restoreOr is how to settle a checkout whose file is missing: get the file back,
// or discard, once nothing that is left, as locate found it, is still needed.
func (co *checkout) restoreOr(left []string, discard string) string {
	name := shown(path.Base(co.rec.Path))
	if len(left) == 0 {
		return "restore " + name + ", or " + discard
	}
	return "rename the document back to " + name + " if it is one of the files left in " + co.dir +
		", or restore it, or " + co.copyOut() + ", then " + discard
}

// copyOut is the step that keeps what a discard would delete.
func (co *checkout) copyOut() string {
	return "copy out any file in " + co.dir + " that is still needed"
}

// end removes a checkout whose lock is settled, and returns what it had staged
// then, or nothing when another command ended it first. A record that cannot be
// read does not stop the end: what it held when the checkout was opened stands.
func (s *Stores) end(ctx context.Context, co *checkout) (dropped stagedState, err error) {
	err = s.withStore(ctx, co.st, func() error {
		rec, err := s.readRecord(co.st.Key, co.rec.name())
		if err == nil {
			co.rec = rec
		}
		if !errors.Is(err, fs.ErrNotExist) {
			dropped = co.rec.stagedState
		}
		return s.remove(co)
	})
	return dropped, err
}

// remove removes the claims that still name a checkout, its copy, and last its
// record, so that an end that fails can be run again. The caller holds the
// repository's lock.
func (s *Stores) remove(co *checkout) error {
	for _, claim := range co.rec.claims() {
		if err := s.dropClaim(co, claim); err != nil {
			return err
		}
	}
	if err := os.RemoveAll(s.layout.stagedDir(co.st.Key, co.rec.name())); err != nil {
		return fmt.Errorf("docstore: remove staged rebase: %w", err)
	}
	if err := os.RemoveAll(co.dir); err != nil {
		return s.agentErr(co.dir, fmt.Errorf("docstore: remove checkout: %w", err))
	}
	for dir := filepath.Dir(co.dir); dir != s.layout.copiesRoot(); dir = filepath.Dir(dir) {
		if err := removeEmpty(dir); err != nil {
			return s.agentErr(dir, fmt.Errorf("docstore: remove checkout: %w", err))
		}
	}
	if err := removeFile(s.layout.recordFile(co.st.Key, co.rec.name())); err != nil {
		return fmt.Errorf("docstore: remove checkout record: %w", err)
	}
	return nil
}

// dropOldClaims removes the claims that old held and the checkout's record no
// longer does.
func (s *Stores) dropOldClaims(co *checkout, old record) error {
	for _, claim := range old.claims() {
		if !slices.Contains(co.rec.claims(), claim) {
			if err := s.dropClaim(co, claim); err != nil {
				return err
			}
		}
	}
	return nil
}

// dropClaim removes a claim unless another checkout holds it.
func (s *Stores) dropClaim(co *checkout, claim string) error {
	file := s.layout.claimFile(co.st.Key, claim)
	b, err := os.ReadFile(file)
	if err == nil && strings.TrimSpace(string(b)) == co.rec.name() {
		err = removeFile(file)
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("docstore: remove checkout claim: %w", err)
	}
	return nil
}

func removeFile(p string) error {
	if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// removeEmpty removes a directory that holds nothing. The caller holds the lock
// that everything written there is written under.
func removeEmpty(dir string) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) || len(entries) > 0 {
		return nil
	}
	if err != nil {
		return err
	}
	return removeFile(dir)
}

// mintAttempts bounds a search for an id that is free, which a source that
// repeats itself would never end.
const mintAttempts = 100

// tryClaim creates the record of a new checkout, minting its ckid, and takes
// its claims, as one step under the repository's lock. When another checkout holds
// one of them, it returns that checkout and leaves nothing of its own. stale is
// a checkout proven to have lost its lock, whose claims may be taken.
func (s *Stores) tryClaim(co *checkout, stale *record) (blocker *record, err error) {
	for _, claim := range co.rec.claims() {
		held, err := s.claimant(co.st.Key, claim)
		if err != nil {
			return nil, err
		}
		if held != nil && (stale == nil || held.name() != stale.name() || held.Token != stale.Token) {
			return held, nil
		}
	}
	for _, dir := range []string{s.layout.checkoutsDir(co.st.Key), s.layout.claimsDir(co.st.Key)} {
		if err := xdg.Ensure(dir); err != nil {
			return nil, fmt.Errorf("docstore: %w", err)
		}
	}
	if err := s.createRecord(co); err != nil {
		return nil, err
	}
	for _, claim := range co.rec.claims() {
		file := s.layout.claimFile(co.st.Key, claim)
		// What is there names the stale checkout, or one that has ended.
		err := removeFile(file)
		if err == nil {
			err = atomicfile.Create(file, []byte(co.rec.name()+"\n"), 0o600)
		}
		if err != nil {
			return nil, fmt.Errorf("docstore: write checkout claim: %w", err)
		}
	}
	return nil, nil
}

func (s *Stores) createRecord(co *checkout) error {
	for range mintAttempts {
		ckid, err := docformat.MintCkid(s.rand)
		if err != nil {
			return fmt.Errorf("docstore: %w", err)
		}
		rec := co.rec
		rec.Ckid, rec.Started = ckid, s.now()
		b, err := encodeRecord(rec)
		if err != nil {
			return err
		}
		err = atomicfile.Create(s.layout.recordFile(co.st.Key, rec.name()), b, 0o600)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err == nil || errors.Is(err, atomicfile.ErrNotDurable) {
			co.rec, co.dir = rec, s.layout.copyDir(co.st.Key, rec)
		}
		if err != nil {
			return fmt.Errorf("docstore: write checkout record: %w", err)
		}
		return nil
	}
	return errors.New("docstore: every new checkout id is already taken, so the random source may be repeating itself")
}

// LiveCheckout is the checkout that is editing a document on this machine.
type LiveCheckout struct {
	// Path is the file being edited, or the checkout's directory while it has
	// none.
	Path string
	Age  time.Duration
}

func (s *Stores) live(st Store, rec record) *LiveCheckout {
	co := &checkout{st: st, rec: rec, dir: s.layout.copyDir(st.Key, rec)}
	return &LiveCheckout{Path: co.file(), Age: s.age(rec)}
}

func (s *Stores) age(rec record) time.Duration { return max(s.now().Sub(rec.Started), 0) }

// claimOf is the claim that a document's live checkout holds.
func claimOf(d Document) string {
	if d.ID == "" {
		return pathClaim(d.Path)
	}
	return d.ID
}

// liveRecord returns the record of the document's live checkout, or nil. A
// checkout that recorded a lock it no longer holds is stale, and not live. An
// error is returned when that cannot be told.
func (s *Stores) liveRecord(ctx context.Context, d Document) (*record, error) {
	rec, err := s.claimant(d.Store.Key, claimOf(d))
	if err != nil || rec == nil {
		return nil, err
	}
	live, err := s.stillLive(ctx, d.Store, *rec)
	if err != nil || !live {
		return nil, err
	}
	return rec, nil
}

// stillLive reports whether a checkout that its claim names is live, which asks
// the host when it recorded a lock.
func (s *Stores) stillLive(ctx context.Context, st Store, rec record) (bool, error) {
	if rec.Token == "" {
		return true, nil
	}
	_, locks, err := s.hostOf(ctx, nil, st)
	if err != nil {
		return false, err
	}
	return s.holdsLock(ctx, st, locks, rec)
}

// liveCheckout returns the checkout that a document's claim names, or nil. It
// does not ask whether the checkout still holds its lock.
func (s *Stores) liveCheckout(d Document) (*LiveCheckout, error) {
	rec, err := s.claimant(d.Store.Key, claimOf(d))
	if err != nil || rec == nil {
		return nil, err
	}
	return s.live(d.Store, *rec), nil
}

// newDocument returns the document that a checkout on this machine is creating
// under id, in one of the stores with the keys, or nil.
func (ses *session) newDocument(keys []string, id string) (*Document, error) {
	for _, key := range keys {
		st := ses.reg.byKey(key)
		rec, err := ses.stores.claimant(st.Key, id)
		if err != nil {
			return nil, err
		}
		if rec != nil && rec.Kind == kindNew {
			return &Document{Store: st, Kind: ses.kinds[st.Key], ID: id, Name: rec.ext().Classify(rec.Path).Name, Path: rec.Path}, nil
		}
	}
	return nil, nil
}
