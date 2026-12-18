package docstore

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/doc/docaddress"
	"github.com/p3bot/x/doc/docformat"
	"github.com/p3bot/x/git/githost"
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
	// Unchanged reports that there was nothing to commit, because nothing was
	// changed or the head already holds the staged metadata, and the checkout
	// ended as Discard ends one. It is false when a later change kept the checkout.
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
		if finished, err = s.finishRebase(ctx, co); err != nil || finished != nil {
			return err
		}
		if e, err = s.readEdit(ctx, co); err != nil {
			return err
		}
		return s.checkMarkers(e)
	})
	// An interrupted checkin's rebase is all that this one does.
	if finished != nil {
		out.CheckoutInfo, out.Rebase = co.info(), finished
		return out, kept(co, join(s.errRebased(co, *finished), err))
	}
	if err != nil {
		return out, kept(co, err)
	}
	c := &committer{stores: s, edit: e, out: &out}
	if !e.unchanged() {
		if err := c.run(ctx); err != nil {
			return out, kept(co, err)
		}
	}
	if out.Commit == "" {
		var cost githost.Cost
		out.Lock, cost, err = s.releaseLock(ctx, co)
		out.Cost.Add(cost)
		if err != nil {
			return out, kept(co, err)
		}
		left, conflicts, err := s.endCheckin(ctx, e, "")
		if left {
			out.CheckoutInfo = co.info()
			return out, kept(co, join(s.errChangedSince(co, "", conflicts), err))
		}
		out.Unchanged = err == nil
		return out, kept(co, err)
	}
	out.Address, out.New, out.Lock = fileAddress(co.st, e.bodyPath()), false, LockNone
	if co.rec.Kind == kindConfig {
		out.Address = docaddress.Address{}
	}
	if c.w.hold != nil {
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
	left, conflicts, err := s.endCheckin(ctx, e, out.Commit)
	if left {
		out.CheckoutInfo = co.info()
		// The conflict comes first, as its code is the one to report.
		return out, kept(co, join(s.errChangedSince(co, out.Commit, conflicts), join(err, indexErr)))
	}
	if err := join(indexErr, err); err != nil {
		return out, fmt.Errorf("%s is checked in as %s, but not cleanly: %w", co.label(), out.Commit, err)
	}
	return out, nil
}

// endCheckin ends the checkout of an edit that was committed as commit, or had
// nothing to commit when that is empty. Its lock is settled already. When a file
// or the staged metadata changed since the edit was read, it keeps the checkout
// instead, ready for another checkin, and reports true, whatever fails after the
// record says so. conflicts are the later staged fields that commit gave another
// value: the next checkin commits them, so only this call can report them.
func (s *Stores) endCheckin(ctx context.Context, e *edit, commit string) (left bool, conflicts []FieldConflict, err error) {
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
		if same && rec.StagedRow == co.rec.StagedRow {
			return s.remove(co)
		}

		old, target := co.rec, e.bodyPath()
		// A rebase by another command already put the record on a later base.
		rebased := rec.Base != old.Base || rec.Pending != nil
		if commit == "" || rebased {
			err = s.save(co, func(rec *record) { rec.Token = "" })
			left = replaced(err)
			return err
		}
		// The record takes either name until it moves, and only the committed one
		// after.
		if from, to := filepath.Join(co.dir, e.body), filepath.Join(co.dir, path.Base(target)); present(from) && !present(to) {
			if err := os.Rename(from, to); err != nil {
				return fmt.Errorf("docstore: rename checked-in document: %w", err)
			}
		}
		row := record{ID: rec.ID, RowBase: commit}
		if rec.StagedRow != old.StagedRow {
			if row, conflicts, err = s.stagedSince(ctx, co.st, old, rec, commit); err != nil {
				return err
			}
		}
		err = s.save(co, func(rec *record) {
			rec.Base, rec.RowBase, rec.Path, rec.Token, rec.StagedRow = commit, row.RowBase, target, "", row.StagedRow
			if rec.Kind != kindConfig {
				rec.Kind = kindDocument
			}
		})
		if left = replaced(err); err != nil {
			return err
		}
		return s.dropOldClaims(co, old)
	})
	return left, conflicts, err
}

// stagedSince returns later with its row moved onto commit, which holds what was
// staged in committed, and the fields that commit gave another value.
func (s *Stores) stagedSince(ctx context.Context, st Store, committed, later record, commit string) (record, []FieldConflict, error) {
	_, base, err := s.stagedRows(ctx, st, committed)
	if err != nil {
		return record{}, nil, err
	}
	_, row, err := s.stagedRows(ctx, st, later)
	if err != nil {
		return record{}, nil, err
	}
	conflicts, err := s.rebaseRow(ctx, st, &later, commit, base, row)
	return later, conflicts, err
}

// errChangedSince reports a checkout kept by endCheckin, with its conflicts.
func (s *Stores) errChangedSince(co *checkout, commit string, conflicts []FieldConflict) error {
	v := s.settings.Vocabulary
	fix := command(v.Checkin, co.file(), "check it in") + " again to commit the later change"
	if len(conflicts) > 0 {
		fix = v.rowConflictFix(co.label()) + ", then " + fix
	}
	done := "nothing was committed"
	if commit != "" {
		done = "the edit before that is committed as " + commit
	}
	return fault.CodeConflict.New(
		fmt.Sprintf("the checkout of %s changed while it was being checked in; %s, and the later change is still in the checkout", co.label(), done), fix).
		WithDetails(conflictDetails(conflicts)...)
}

// refreshIndex brings a store's index to its head.
func (s *Stores) refreshIndex(ctx context.Context, key string) error {
	cover := func(reg registry) ([]Store, error) {
		if !reg.has(key) {
			return nil, errForgotten(key)
		}
		return []Store{reg.byKey(key)}, nil
	}
	return s.withIndex(ctx, nil, cover, func(*session) error { return nil })
}

// committer commits one edit.
type committer struct {
	*edit
	stores *Stores
	out    *CheckedIn
	w      *branchWriter
}

// run commits the edit, and sets out.Commit. It leaves that empty when the head
// already holds all that the edit changes.
func (c *committer) run(ctx context.Context) error {
	s, co := c.stores, c.co
	if co.settings.ReadOnly {
		return s.errReadOnlyMachine(co.st)
	}
	reg, err := s.loadRegistry(ctx)
	if err != nil {
		return err
	}
	if c.w, err = s.newBranchWriter(ctx, reg, co.st, &c.out.Cost); err != nil {
		return err
	}
	if co.rec.Token != "" {
		if c.w.hold, err = c.w.locks.Resume(co.rec.ID, co.rec.Token, co.label()); err != nil {
			return err
		}
	}
	return c.w.loop(ctx, s.settings.Vocabulary.againFix(), c.attempt)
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
	case c.w.hold != nil:
		err = c.w.hold.Verify(ctx)
	case co.rec.Kind != kindConfig:
		if err = c.w.locks.CheckFree(ctx, co.rec.ID, co.label()); err != nil {
			err = s.withHolderPath(ctx, c.w.locks, co.st, co.rec.ID, err)
		}
	}
	if err != nil {
		return false, err
	}
	lockIDs := 0
	if co.rec.Kind == kindConfig {
		held, err := c.w.locks.List(ctx)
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

	if commit == "" {
		return true, nil
	}
	landed, err := c.w.submit(ctx, head, commit, "the checkin of "+co.label(), s.settings.Vocabulary.againFix())
	if landed {
		c.out.Commit = commit
	}
	return landed, err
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
	if _, err := s.writable(cfg, at.Path, subjectLabel(co.st, at)); err != nil {
		return "", err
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
		row, err := s.firstRow(ctx, co.st, rec, head, t, storeDir(target))
		if err != nil {
			return "", err
		}
		write, err := rowChange(rec.ID, row, cfg.Schema, c.schemaFix())
		if err != nil {
			return "", err
		}
		changes = append(changes, write)
	case rec.StagedRow != "":
		row, err := c.mergeStaged(ctx, head, t)
		if err != nil {
			return "", err
		}
		if row != nil {
			write, err := rowChange(rec.ID, row, cfg.Schema, c.schemaFix())
			if err != nil {
				return "", err
			}
			changes = append(changes, write)
		}
	}
	if len(changes) == 0 {
		return "", nil
	}
	return s.commit(ctx, co.st, head, changes, s.settings.CommitPrefix+"checkin "+portable(co.st, target), c.w.author)
}

// mergeStaged merges the staged row into the row at head, and returns the row to
// write, or nil when head already holds every staged value. On a conflict the
// staged row is first moved onto head, where the next checkin applies it.
func (c *committer) mergeStaged(ctx context.Context, head string, t tree) (docformat.Row, error) {
	s, co := c.stores, c.co
	base, staged, err := s.stagedRows(ctx, co.st, co.rec)
	if err != nil {
		return nil, err
	}
	now, err := s.readRow(ctx, co.st, t, co.rec.ID)
	if err != nil {
		return nil, err
	}
	merged, conflicts := mergeRows(base, now, staged)
	if len(conflicts) > 0 {
		moved := co.rec
		if err := stageRow(&moved, head, now, merged); err != nil {
			return nil, err
		}
		err := s.save(co, func(rec *record) { rec.RowBase, rec.StagedRow = moved.RowBase, moved.StagedRow })
		if !replaced(err) {
			return nil, err
		}
		// The next checkin finds no conflict, so this one reports it whatever else
		// failed.
		v := s.settings.Vocabulary
		return nil, join(errRowConflict(co.label(), v.rowConflictFix(co.label())+", then "+v.againFix(), conflicts), err)
	}
	if len(changedFields(now, merged)) == 0 {
		return nil, nil
	}
	touch(merged, s.now())
	return merged, nil
}

func (c *committer) schemaFix() string {
	v := c.stores.settings.Vocabulary
	return command(v.MetaSet, c.co.label()+" <field> <value>", "correct the staged metadata") + ", then " + v.againFix()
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

// rowChange validates a row and returns the write of it. fix says how to correct
// a row that is SCHEMA_INVALID.
func rowChange(id string, row docformat.Row, schema docformat.Schema, fix string) (change, error) {
	if violations := docformat.ValidateRow(row, schema); len(violations) > 0 {
		return change{}, CodeSchemaInvalid.New(describeViolations(violations), fix)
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

func describeViolations(violations []docformat.Violation) string {
	problems := make([]string, len(violations))
	for i, v := range violations {
		problems[i] = fmt.Sprintf("%s: %s (%s)", v.Field, v.Value, v.Rule)
		if len(v.Accepted) > 0 {
			accepted := make([]string, len(v.Accepted))
			for j, value := range v.Accepted {
				accepted[j] = shown(value)
			}
			problems[i] += ", want one of " + strings.Join(accepted, ", ")
		}
	}
	return "the metadata does not fit the store's schema: " + strings.Join(problems, "; ")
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
	return s.commit(ctx, co.st, head, c.changes(), s.settings.CommitPrefix+"store config checkin "+co.st.Name, c.w.author)
}

func (s *Stores) errBadConfig(problem string) *fault.Error {
	return CodeStoreConfigInvalid.New("the checked-out config.cue is not valid: "+problem,
		"correct the file, then "+s.settings.Vocabulary.againFix())
}

func sortedKeys[V any](m map[string]V) []string { return slices.Sorted(maps.Keys(m)) }
