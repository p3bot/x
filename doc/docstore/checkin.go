package docstore

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math/rand/v2"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/doc/docaddress"
	"github.com/p3bot/x/doc/docformat"
	"github.com/p3bot/x/git/gitcli"
	"github.com/p3bot/x/git/githost"
	"github.com/p3bot/x/git/gitlock"
)

// CheckedIn is how a checkin ended.
type CheckedIn struct {
	// CheckoutInfo is the checkout. Once it is committed or unchanged its Path
	// is gone, unless the checkout changed while it was being checked in: the
	// error is then CONFLICT, and Path is the file that holds the later change.
	// After a rebase its Path is the document's, which can be new.
	CheckoutInfo
	// Commit is the commit that holds the edit, or empty when none was made.
	Commit string
	// Unchanged reports that there was nothing to commit, and the checkout ended
	// as Discard ends one. It is false when a later change kept the checkout.
	Unchanged bool
	// Lock is what became of the checkout's lock, once it is committed or had
	// nothing to commit. A checkout that a later change kept holds no lock.
	Lock LockEnd
	// Added, Replaced, and Removed are the attachments the commit changed, by
	// filename.
	Added, Replaced, Removed []string
	// Rebase is set when the error is REBASED or CONFLICTED.
	Rebase *Rebase
	Cost   githost.Cost
}

// Checkin commits the checkout that p, any path in its directory, names, and
// ends it. A checkout with nothing to commit ends as Discard ends one.
//
// When the head changed a file that the checkin writes, nothing is committed:
// the checkout is brought up to that head, and the error is REBASED, or
// CONFLICTED when some changes could not be combined. Every refusal keeps the
// checkout, and one that is worth repeating says what it kept.
//
// A file that changes after Checkin read it is not in the commit. The checkout
// is then kept with the change, moved onto the commit when there is one, and the
// error is CONFLICT.
//
// An error carries the CheckedIn with fault.WithResult. Its Commit is set when
// the edit was committed and only what follows failed.
func (s *Stores) Checkin(ctx context.Context, p string) (CheckedIn, error) {
	out, err := s.checkin(ctx, p)
	if err != nil && out.Ckid != "" {
		err = fault.WithResult(err, out)
	}
	return out, err
}

// checkin is Checkin without the result on its error.
func (s *Stores) checkin(ctx context.Context, p string) (CheckedIn, error) {
	co, err := s.openCheckout(ctx, p)
	if err != nil {
		return CheckedIn{}, err
	}
	out := CheckedIn{CheckoutInfo: co.info()}
	var e *edit
	var finished *Rebase
	err = s.withStore(ctx, co.st.Key, func() error {
		if finished, err = s.finishRebase(co); err != nil || finished != nil {
			return err
		}
		if e, err = s.readEdit(ctx, co); err != nil {
			return err
		}
		return s.checkMarkers(e)
	})
	if err != nil {
		return out, kept(co, err)
	}
	// An interrupted checkin's rebase is all that this one does.
	if finished != nil {
		out.CheckoutInfo, out.Rebase = co.info(), finished
		return out, kept(co, s.errRebased(co, *finished))
	}
	if e.unchanged() {
		if out.Lock, out.Cost, err = s.releaseLock(ctx, co); err != nil {
			return out, kept(co, err)
		}
		left, err := s.endCheckin(ctx, e, "")
		if left {
			out.CheckoutInfo = co.info()
			return out, kept(co, s.errChangedSince(co, ""))
		}
		out.Unchanged = err == nil
		return out, kept(co, err)
	}

	c := &committer{stores: s, edit: e, out: &out}
	if err := c.run(ctx); err != nil {
		return out, kept(co, err)
	}
	out.Address, out.New, out.Lock = fileAddress(co.st, e.bodyPath()), false, LockNone
	if co.rec.Kind == kindConfig {
		out.Address = docaddress.Address{}
	}
	if c.hold != nil {
		out.Lock = LockReleased
	}
	for _, key := range e.changed() {
		_, was := e.base[key]
		_, held := e.files[key]
		switch {
		case key == bodyKey:
		case !was:
			out.Added = append(out.Added, key)
		case held:
			out.Replaced = append(out.Replaced, key)
		default:
			out.Removed = append(out.Removed, key)
		}
	}

	ctx, cancel := detached(ctx)
	defer cancel()
	indexErr := s.refreshIndex(ctx, co.st.Key)
	left, err := s.endCheckin(ctx, e, out.Commit)
	if left {
		out.CheckoutInfo = co.info()
		// The conflict comes first, as its code is the one to report.
		return out, kept(co, join(s.errChangedSince(co, out.Commit), indexErr))
	}
	if err := join(indexErr, err); err != nil {
		return out, fmt.Errorf("%s is checked in as %s, but not cleanly: %w", co.label(), out.Commit, err)
	}
	return out, nil
}

// endCheckin ends the checkout of an edit that was committed as commit, or had
// nothing to commit when that is empty. Its lock is settled already. When a file
// changed since the edit was read, it keeps the checkout instead, ready for
// another checkin, and reports true.
func (s *Stores) endCheckin(ctx context.Context, e *edit, commit string) (left bool, err error) {
	co := e.co
	err = s.withStore(ctx, co.st.Key, func() error {
		rec, err := s.readRecord(co.st.Key, co.rec.name())
		if errors.Is(err, fs.ErrNotExist) {
			// Another command ended it, and a later change with it.
			return s.remove(co)
		}
		if err != nil {
			return err
		}
		same, err := e.onDisk()
		if err != nil {
			return err
		}
		if same {
			return s.remove(co)
		}

		old, target := co.rec, e.bodyPath()
		// A rebase by another command already put the record on a later base.
		rebased := rec.Base != old.Base || rec.Pending != nil
		if commit == "" || rebased {
			err = s.save(co, func(rec *record) { rec.Token = "" })
			left = err == nil
			return err
		}
		// The record takes either name until it moves, and only the committed one
		// after.
		if from, to := filepath.Join(co.dir, e.body), filepath.Join(co.dir, path.Base(target)); present(from) && !present(to) {
			if err := os.Rename(from, to); err != nil {
				return fmt.Errorf("docstore: rename checked-in document: %w", err)
			}
		}
		if err := s.save(co, func(rec *record) {
			rec.Base, rec.RowBase, rec.Path, rec.Token, rec.StagedRow = commit, commit, target, "", ""
			if rec.Kind != kindConfig {
				rec.Kind = kindDocument
			}
		}); err != nil {
			return err
		}
		left = true
		return s.dropOldClaims(co, old)
	})
	return left && err == nil, err
}

// errChangedSince reports a checkout kept by endCheckin.
func (s *Stores) errChangedSince(co *checkout, commit string) error {
	done := "nothing was committed"
	if commit != "" {
		done = "the edit before that is committed as " + commit
	}
	return fault.CodeConflict.New(
		fmt.Sprintf("the checkout of %s changed while it was being checked in; %s, and the later change is still in the checkout", co.label(), done),
		command(s.settings.Vocabulary.Checkin, co.file(), "check it in")+" again to commit the later change")
}

// refreshIndex brings a store's index to its head.
func (s *Stores) refreshIndex(ctx context.Context, key string) error {
	cover := func(reg registry) ([]Store, error) {
		if !reg.has(key) {
			return nil, errUnregistered(key)
		}
		return []Store{reg.byKey(key)}, nil
	}
	return s.withIndex(ctx, cover, func(*session) error { return nil })
}

// Bounds of the checkin loop, which runs again when another writer moved the
// branch between the head it built on and its write.
const (
	checkinAttempts = 8
	retryBase       = 50 * time.Millisecond
	retryMax        = 2 * time.Second
)

// committer commits one edit.
type committer struct {
	*edit
	stores *Stores
	out    *CheckedIn
	host   *githost.Host
	locks  *gitlock.Locks
	// hold is nil for a checkout with no lock.
	hold   *gitlock.Hold
	branch string
	author gitcli.Signature
}

func (c *committer) run(ctx context.Context) error {
	s, co := c.stores, c.co
	if co.settings.ReadOnly {
		return s.errReadOnlyMachine(co.st)
	}
	reg, err := s.loadRegistry(ctx)
	if err != nil {
		return err
	}
	if c.author, err = s.identity(ctx, reg, co.st); err != nil {
		return err
	}
	if c.host, c.locks, err = s.hostOf(co.st); err != nil {
		return err
	}
	if co.rec.Token != "" {
		if c.hold, err = c.locks.Resume(co.rec.ID, co.rec.Token, co.label()); err != nil {
			return err
		}
	}
	info, err := c.host.RepoInfo(ctx)
	if err != nil {
		return err
	}
	c.branch = "refs/heads/" + info.DefaultBranch

	for n := 1; ; n++ {
		landed, err := c.attempt(ctx)
		if _, coded := errors.AsType[codedError](err); n > 1 && !coded && errors.Is(err, context.DeadlineExceeded) {
			return c.contended(n, err)
		}
		if err != nil || landed {
			return err
		}
		wait := min(retryBase<<(n-1), retryMax)
		wait += rand.N(wait / 2)
		if deadline, ok := ctx.Deadline(); n == checkinAttempts || (ok && time.Until(deadline) < wait) {
			return c.contended(n, nil)
		}
		if err := s.sleep(ctx, wait); err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return c.contended(n, err)
			}
			return fmt.Errorf("docstore: waiting to check in again: %w", err)
		}
	}
}

func (c *committer) contended(attempts int, cause error) error {
	return CodeContended.New(
		fmt.Sprintf("other writers moved the branch of store %s on each of %d attempts", c.co.st.AddressName, attempts),
		c.stores.settings.Vocabulary.againFix()).WithCause(cause)
}

// attempt builds the commit on the current head and submits it. It reports
// false when another writer moved the branch first.
//
// The head is read before the lock. A later holder's checkin lands only after
// this checkout's lock is gone, so a lock still its own proves that the head
// read before it holds no such checkin.
func (c *committer) attempt(ctx context.Context) (bool, error) {
	s, co := c.stores, c.co
	head, err := s.repo(co.st).head(ctx)
	if err != nil {
		return false, fmt.Errorf("store %s: %w", co.st.AddressName, err)
	}
	switch {
	case c.hold != nil:
		err = c.hold.Verify(ctx)
	case co.rec.Kind != kindConfig:
		if err = c.locks.CheckFree(ctx, co.rec.ID, co.label()); err != nil {
			err = s.withHolderPath(ctx, c.locks, co, err)
		}
	}
	if err != nil {
		return false, err
	}
	lockIDs := 0
	if co.rec.Kind == kindConfig {
		held, err := c.locks.List(ctx)
		if err != nil {
			return false, err
		}
		lockIDs = len(held)
	}

	var commit string
	err = s.withStore(ctx, co.st.Key, func() error {
		if err := s.unmoved(co); err != nil {
			return err
		}
		if co.rec.Kind == kindConfig {
			commit, err = c.buildConfig(ctx, head, lockIDs)
		} else {
			commit, err = c.buildDocument(ctx, head)
		}
		return err
	})
	if err != nil {
		return false, err
	}

	c.out.Cost.BranchAttempts++
	update := githost.RefUpdate{Name: c.branch, Old: githost.At(head), New: githost.At(commit)}
	lost, cause, err := c.submit(ctx, update)
	switch {
	case err != nil:
		return false, err
	case cause != nil:
		return false, fault.CodeUpstreamError.New(
			fmt.Sprintf("whether the checkin of %s landed cannot be told, so it may have: %v", co.label(), cause),
			s.settings.Vocabulary.againFix()).WithCause(cause)
	case lost:
		return false, nil
	}
	c.out.Commit = commit
	return true, nil
}

// errNoCause stands in for the cause an unresolved write did not give.
var errNoCause = errors.New("the host did not say")

// submit moves the branch, and with a hold ends the lock in the same write. It
// reports a lost branch, or why the write is unresolved.
func (c *committer) submit(ctx context.Context, update githost.RefUpdate) (lost bool, unresolved, err error) {
	if c.hold != nil {
		res, err := c.hold.Commit(ctx, gitlock.Write{Branch: &update})
		c.out.Cost.Add(res.Cost)
		if err == nil && res.Outcome == gitlock.Unresolved {
			return false, causeOf(res.Cause), nil
		}
		return res.Outcome == gitlock.BranchLost, nil, err
	}
	res, err := c.host.Transact(ctx, githost.Transaction{Updates: []githost.RefUpdate{update}})
	c.out.Cost.Add(res.Cost)
	if err == nil && res.Outcome == githost.Unresolved {
		return false, causeOf(res.Cause), nil
	}
	return res.Outcome == githost.Lost, nil, err
}

func causeOf(err error) error {
	if err == nil {
		return errNoCause
	}
	return err
}

// buildDocument checks the edit against head and returns a commit of it. The
// caller holds the store's lock.
func (c *committer) buildDocument(ctx context.Context, head string) (string, error) {
	s, co, rec := c.stores, c.co, c.co.rec
	src, err := s.config(ctx, co.st, head)
	if err != nil {
		return "", err
	}
	cfg, err := s.decodeConfig(co.st, src)
	if err != nil {
		return "", err
	}
	t, err := s.repo(co.st).tree(ctx, head)
	if err != nil {
		return "", err
	}
	now := t.files(rec)
	if _, held := now[bodyKey]; !held && rec.Kind != kindNew {
		return "", CodeDeletedAtHead.New(fmt.Sprintf("%s was deleted, moved, or registered by another writer since it was checked out", co.label()),
			s.settings.Vocabulary.discardFix()+", or keep the text by creating a new document from the copy first")
	}
	// The policy is that of where the document is now, which another writer can
	// have moved it to.
	at := rec
	if body, held := now[bodyKey]; held {
		at.Path = body.path
		if at.Kind == kindNew {
			at.Kind = kindDocument
		}
	}
	policy, err := cfg.Policies.Resolve(storeDir(at.Path))
	if err != nil {
		return "", err
	}
	if policy == docformat.PolicyReadonly {
		return "", s.errReadOnlyPolicy(subjectLabel(co.st, at))
	}
	// Only an earlier write can have put a minted id at the head, so nothing
	// there was the base of this edit.
	if rec.Kind == kindNew || (rec.Kind == kindUnregistered && now[bodyKey].path != rec.Path) {
		if _, held := now[bodyKey]; held {
			return "", s.rebase(ctx, c, head, now, fileSet{}, nil)
		}
	} else if c.moved(now) {
		return "", s.rebase(ctx, c, head, now, c.base, c.baseData)
	}

	target := c.bodyPath()
	if err := s.checkName(co.st, t, target, rec, c.nameFix); err != nil {
		return "", err
	}
	changes := c.changes()
	for _, ch := range changes {
		if ch.path != target && int64(len(ch.data)) > cfg.SizeCap {
			return "", errTooLarge(path.Base(ch.path), cfg.SizeCap)
		}
	}
	switch {
	case rec.Kind == kindNew || rec.Kind == kindUnregistered:
		row, err := s.firstRow(ctx, co.st, rec, head, t, path.Dir(target))
		if err != nil {
			return "", err
		}
		write, err := s.rowChange(rec.ID, row, cfg.Schema)
		if err != nil {
			return "", err
		}
		changes = append(changes, write)
	case rec.StagedRow != "":
		// Nothing stages a row on a committed document yet. Committing without
		// it would lose it.
		return "", fmt.Errorf("docstore: %s has staged metadata, which this version cannot write", co.label())
	}
	return s.commit(ctx, co.st, head, changes, s.settings.CommitPrefix+"checkin "+portable(co.st, target), c.author)
}

// portable is a file's address under the store's real name, which a commit is
// read by on every machine.
func portable(st Store, file string) string {
	st.AddressName = st.Name
	if a := fileAddress(st, file); a != (docaddress.Address{}) {
		return a.String()
	}
	return st.Name + " " + docformat.Classify(file).ID
}

// moved reports whether the head changed the body, or an attachment that the
// checkout changes too.
func (e *edit) moved(now fileSet) bool {
	return slices.ContainsFunc(append(e.changed(), bodyKey), func(key string) bool { return !e.base[key].same(now[key]) })
}

// nameFix words the remedy for a name that another document took.
func (c *committer) nameFix(address, other string) string {
	v, rec := c.stores.settings.Vocabulary, c.co.rec
	if rec.Kind == kindDocument {
		if other == "" {
			other = "that document"
		}
		return command(v.Move, other+" <new address>", "move "+other) + " to give the other one another name, then " + v.againFix()
	}
	return v.getFirst(address) + ": if that document covers the same thing, " + command(v.Discard, c.co.dir, "discard this checkout") +
		"; otherwise rename the file to " + rec.ID + "-<new name>.md and " + v.againFix()
}

func errTooLarge(name string, sizeCap int64) error {
	text, err := docformat.FormatSize(sizeCap)
	if err != nil {
		return fmt.Errorf("docstore: %w", err)
	}
	return CodeTooLarge.New(fmt.Sprintf("%s is over the store's size cap of %s", name, text),
		"make the file smaller, or keep it somewhere else and link to it").WithDetails([2]string{"size_cap", text})
}

// rowChange validates a row and returns the write of it.
func (s *Stores) rowChange(id string, row docformat.Row, schema docformat.Schema) (change, error) {
	if violations := docformat.ValidateRow(row, schema); len(violations) > 0 {
		problems := make([]string, len(violations))
		for i, v := range violations {
			problems[i] = fmt.Sprintf("%s: %s (%s)", v.Field, v.Value, v.Rule)
			if len(v.Accepted) > 0 {
				problems[i] += ", want one of " + strings.Join(v.Accepted, ", ")
			}
		}
		return change{}, CodeSchemaInvalid.New("the metadata does not fit the store's schema: "+strings.Join(problems, "; "),
			command(s.settings.Vocabulary.MetaSet, id+" <field> <value>", "correct the staged metadata")+", then "+s.settings.Vocabulary.againFix())
	}
	data, err := docformat.EncodeRow(row, schema)
	if err != nil {
		return change{}, fmt.Errorf("docstore: %w", err)
	}
	p, err := docformat.RowPath(id)
	if err != nil {
		return change{}, fmt.Errorf("docstore: %w", err)
	}
	return change{path: p, mode: fileMode, data: data}, nil
}

// buildConfig is buildDocument for a config checkout. locks is how many locks
// the repository holds.
func (c *committer) buildConfig(ctx context.Context, head string, locks int) (string, error) {
	s, co := c.stores, c.co
	current, err := s.config(ctx, co.st, head)
	if err != nil {
		return "", err
	}
	t, err := s.repo(co.st).tree(ctx, head)
	if err != nil {
		return "", err
	}
	if now := t.files(co.rec); c.moved(now) {
		return "", s.rebase(ctx, c, head, now, c.base, c.baseData)
	}
	next, err := docformat.DecodeConfig(c.files[bodyKey])
	if err != nil {
		return "", s.errBadConfig(err.Error()).WithCause(err)
	}
	if next.Name != co.st.Name {
		return "", s.errBadConfig(fmt.Sprintf("name: a store's name never changes, want %q, got %q", co.st.Name, next.Name))
	}
	// A config that does not decode names no driver to compare with.
	was, err := docformat.DecodeConfig(current)
	if (err == nil || next.Driver != "") && was.Driver != next.Driver && locks > 0 {
		return "", fault.CodeConflict.New(
			fmt.Sprintf("the driver of store %s cannot change while the store has locks, and it has %d", co.st.AddressName, locks),
			"keep the driver as it is, or check in or discard every checkout of the store on every machine first")
	}
	return s.commit(ctx, co.st, head, c.changes(), s.settings.CommitPrefix+"store config checkin "+co.st.Name, c.author)
}

func (s *Stores) errBadConfig(problem string) *fault.Error {
	return CodeStoreConfigInvalid.New("the checked-out config.cue is not valid: "+problem,
		"correct the file, then "+s.settings.Vocabulary.againFix())
}

func sortedKeys[V any](m map[string]V) []string { return slices.Sorted(maps.Keys(m)) }
