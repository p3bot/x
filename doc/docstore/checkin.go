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
	// StagedFields names the metadata fields that were staged when the checkout
	// was read, sorted, whatever became of them. It is empty for fields that an
	// older version of this module staged.
	StagedFields []string
	// Rebase is set when the error is REBASED or CONFLICTED.
	Rebase *Rebase
	// Notices holds the notice of the store's move, when the checkin found its
	// repository renamed or transferred.
	Notices []Notice
	Cost    githost.Cost
}

// Checkin commits the checkout that p, any path in its directory, names, and
// ends it. A checkout with nothing to commit ends as Discard ends one.
//
// When the head changed a file that the checkin writes, nothing is committed:
// the checkout is brought up to that head, and the error is REBASED, or
// CONFLICTED when some changes could not be combined. A document that the
// checkout emptied is DOCUMENT_EMPTY. Every refusal keeps the checkout, and one
// that is worth repeating says what it kept.
//
// A file that changes after Checkin read it is not in the commit. The checkout
// is then kept with the change, moved onto the commit when there is one, and the
// error is CONFLICT.
//
// An error carries the CheckedIn with fault.WithResult. Its Commit is set when
// the edit was committed and only what follows failed.
func (s *Stores) Checkin(ctx context.Context, p string) (CheckedIn, error) {
	rd := newReading()
	out, err := s.checkin(ctx, rd, p)
	out.Notices = rd.notices
	if err != nil && out.Ckid != "" {
		err = fault.WithResult(err, out)
	}
	return out, err
}

// checkin is Checkin without the result on its error, or its notices, which it
// gives rd.
func (s *Stores) checkin(ctx context.Context, rd *reading, p string) (CheckedIn, error) {
	co, err := s.openCheckout(ctx, p)
	if err != nil {
		return CheckedIn{}, err
	}
	out := CheckedIn{CheckoutInfo: co.info(), StagedFields: co.rec.StagedFields}
	if err := s.holdKind(ctx, rd, co, useEdit); err != nil {
		return out, s.kept(co, false, err)
	}
	var e *edit
	var finished *Rebase
	read := func() error {
		return s.withStore(ctx, co.st, func() (err error) {
			if finished, err = s.finishRebase(ctx, co); err != nil || finished != nil {
				return err
			}
			if e, err = s.readEdit(ctx, co); err != nil {
				return err
			}
			if err := s.checkEmptied(e); err != nil {
				return err
			}
			return s.checkMarkers(e)
		})
	}
	err = read()
	if raised, capErr := s.raisedCap(ctx, rd, co.st, err); raised {
		err = read()
	} else {
		err = capErr
	}
	out.StagedFields = co.rec.StagedFields
	// An interrupted checkin's rebase is all that this one does.
	if finished != nil {
		out.CheckoutInfo, out.Rebase = co.info(), finished
		return out, s.kept(co, false, join(s.errRebased(co, *finished), err))
	}
	if err != nil {
		return out, s.kept(co, false, err)
	}
	c := &committer{stores: s, rd: rd, edit: e, out: &out}
	if !e.unchanged() {
		if err := c.run(ctx); err != nil {
			return out, s.kept(co, false, err)
		}
	}
	if out.Commit == "" {
		var cost githost.Cost
		out.Lock, cost, err = s.releaseLock(ctx, rd, co)
		out.Cost.Add(cost)
		if err != nil {
			return out, s.kept(co, false, err)
		}
		left, _, conflicts, err := s.endCheckin(ctx, e, "")
		if left {
			out.CheckoutInfo = co.info()
			return out, s.kept(co, true, join(s.errChangedSince(co, "", conflicts), err))
		}
		out.Unchanged = err == nil
		return out, s.kept(co, true, err)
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
	indexErr := join(c.w.unsettled, s.refreshIndex(ctx, co.st))
	// The commit made here has the tree of the one the host stored.
	left, matched, conflicts, err := s.endCheckin(ctx, e, c.commit)
	if left {
		out.CheckoutInfo = co.info()
		// The conflict comes first, as its code is the one to report.
		return out, s.kept(co, true, join(s.errChangedSince(co, out.Commit, conflicts), join(err, indexErr)))
	}
	// Join before settling. A checkout error with no code would otherwise become
	// UNKNOWN and hide a coded index failure joined after it. The settling step
	// is only for a checkout endCheckin did not finish.
	if err != nil {
		err = s.thenSettle(co, matched, join(err, indexErr))
	} else {
		err = indexErr
	}
	if err != nil {
		return out, landed(co.label()+" is checked in as "+out.Commit, err, s.settings.Vocabulary.savedFix(co.st))
	}
	return out, nil
}

// thenSettle ends the fix of err, which stopped the end of a committed checkout,
// with how to settle the checkout while its record is still there. Only one that
// matched the commit is known to hold nothing more, so only its discard needs no
// other step.
func (s *Stores) thenSettle(co *checkout, matched bool, err error) error {
	if err == nil || !present(s.layout.recordFile(co.st.Key, co.rec.name())) {
		return err
	}
	const later = "since the checkout may hold a change made after the one that was saved"
	v := s.settings.Vocabulary
	discard := command(v.Discard, "discard the checkout", arg(co.dir))
	var settle string
	switch {
	case matched:
		settle = discard + ", since the change is saved"
	case co.rec.Token == "":
		settle = command(v.Checkin, "check it in", arg(co.file())) + " again, " + later
	default:
		// The commit ended the lock, so another checkin of this checkout is FENCED.
		settle = steps(co.copyOut()+" and note any metadata staged in it, which the discard drops, "+later, discard,
			command(v.Checkout, "check the document out again", arg(co.rec.ID)),
			"apply what was kept to the new copy", command(v.Checkin, "check it in", choice("<path>")))
	}
	return recode(coded(err, "correct what the message names"), func(c *fault.Error) *fault.Error {
		return c.WithFix(steps(c.Fix(), settle))
	})
}

// endCheckin ends the checkout of an edit that was committed as commit, or had
// nothing to commit when that is empty. Its lock is settled already. When a file
// or the staged metadata changed since the edit was read, it keeps the checkout
// instead, ready for another checkin, and reports true, whatever fails after the
// record says so. conflicts are the later staged fields that commit gave another
// value: the next checkin commits them, so only this call can report them. matched
// reports that the checkout held nothing beyond the edit, whether or not its
// removal then failed.
func (s *Stores) endCheckin(ctx context.Context, e *edit, commit string) (left, matched bool, conflicts []FieldConflict, err error) {
	co := e.co
	err = s.withStore(ctx, co.st, func() error {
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
		if matched = same && rec.StagedRow == co.rec.StagedRow; matched {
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
				return s.agentErr(co.dir, fmt.Errorf("docstore: rename checked-in document: %w", err))
			}
		}
		head := co.st.at(commit)
		row := record{ID: rec.ID, stagedState: stagedState{RowBase: head.commit, RowBaseDir: head.dir}}
		if rec.StagedRow != old.StagedRow {
			if row, conflicts, err = s.stagedSince(ctx, co.st, old, rec, head); err != nil {
				return err
			}
		}
		err = s.save(co, func(rec *record) {
			rec.Base, rec.BaseDir = head.commit, head.dir
			rec.Path, rec.Token, rec.stagedState = target, "", row.stagedState
			if rec.Kind != kindConfig {
				rec.Kind = kindDocument
			}
		})
		if left = replaced(err); err != nil {
			return err
		}
		return s.dropOldClaims(co, old)
	})
	return left, matched, conflicts, err
}

// stagedSince returns later with its row moved onto commit, which holds what was
// staged in committed, and the fields that commit gave another value.
func (s *Stores) stagedSince(ctx context.Context, st Store, committed, later record, commit point) (record, []FieldConflict, error) {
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
	fix := command(v.Checkin, "check it in", arg(co.file())) + " again to commit the later change"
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

// refreshIndex brings a store's index to its clone's head after a write, and
// never syncs first: the clone holds the write, or this machine's own-write
// record makes the next read sync. A hosted store whose head's content cannot be
// fetched is left to the next read, which brings its index up or serves the
// commit it was built at, so that the write is not reported as one to repeat.
func (s *Stores) refreshIndex(ctx context.Context, st Store) error {
	cover := func(reg registry) ([]Store, error) {
		if !reg.has(st.Key) {
			return nil, errForgotten(st.Key)
		}
		return []Store{reg.byKey(st.Key)}, nil
	}
	rd := newReading()
	rd.tried[st.repoKey] = true
	err := s.withIndex(ctx, rd, coverage{pick: cover, rule: kindAny}, func(*session) error { return nil })
	if _, failed := errors.AsType[*fetchError](err); failed {
		return nil
	}
	return err
}

// raisedCap reports whether err is the clone's size cap refusing a file of a
// hosted store, and the host's head, now brought into the clone, may allow it.
// When the sync fails, the clone's cap stands, and the error it returns for err
// says why the host's cap was not read.
func (s *Stores) raisedCap(ctx context.Context, rd *reading, st Store, err error) (bool, error) {
	if !st.hosted() || !hasCode(err, CodeTooLarge) {
		return false, err
	}
	if _, syncErr := s.bringHead(ctx, rd, st); syncErr != nil {
		return false, amend(err, [2]string{"host_cap", "not read: " + syncErr.Error()})
	}
	return true, err
}

// committer commits one edit.
type committer struct {
	*edit
	stores *Stores
	rd     *reading
	out    *CheckedIn
	w      *branchWriter
	// commit is the commit that landed, as made here. out.Commit is the id the
	// host stored it under, which can differ.
	commit string
}

// run commits the edit, and sets out.Commit. It leaves that empty when the head
// already holds all that the edit changes.
func (c *committer) run(ctx context.Context) error {
	s, co := c.stores, c.co
	if co.settings.readOnly() {
		return s.errReadOnlyMachine(co.st)
	}
	reg, err := s.loadRegistry(ctx)
	if err != nil {
		return err
	}
	if c.w, err = s.newBranchWriter(ctx, c.rd, reg, co.st, &c.out.Cost); err != nil {
		return err
	}
	if co.rec.Token != "" {
		if c.w.hold, err = c.w.locks.Resume(co.rec.ID, co.rec.Token, co.label()); err != nil {
			return err
		}
	}
	return c.w.loop(ctx, s.settings.Vocabulary.againFix(), c.attempt)
}

// attempt brings the host's head into the clone, builds the commit on it, and
// submits it. It reports false when another writer moved the branch first.
//
// The head is read before the lock. A later holder's checkin lands only after
// this checkout's lock is gone, so a lock still its own proves that the head
// read before it holds no such checkin.
func (c *committer) attempt(ctx context.Context) (bool, error) {
	s, co := c.stores, c.co
	head, err := c.w.head(ctx)
	if err != nil {
		return false, err
	}
	switch {
	case c.w.hold != nil:
		err = hostFailure(co.st, c.w.hold.Verify(ctx))
	case co.rec.Kind != kindConfig:
		if err = c.w.locks.CheckFree(ctx, co.rec.ID, co.label()); err != nil {
			err = s.withHolderPath(ctx, c.w.locks, co.st, co.rec.ID, hostFailure(co.st, err))
		}
	}
	if err != nil {
		return false, err
	}
	var locks map[string]int
	if co.rec.Kind == kindConfig {
		if locks, err = c.w.locks.Count(ctx); err != nil {
			return false, hostFailure(co.st, err)
		}
	}

	var commit string
	err = s.fetching(ctx, nil, func() (l lack, err error) {
		err = s.withStore(ctx, co.st, func() error {
			if err := s.unmoved(co); err != nil {
				return err
			}
			l, err = s.lacking(ctx, co.st, func() ([]treeFile, error) { return c.reads(ctx, head) })
			if err != nil || !l.none() {
				return err
			}
			if co.rec.Kind == kindConfig {
				commit, err = c.buildConfig(ctx, head, locks)
			} else {
				commit, err = c.buildDocument(ctx, head)
			}
			return err
		})
		return l, err
	})
	if err != nil {
		return false, err
	}

	if commit == "" {
		return true, nil
	}
	landed, stored, err := c.w.submit(ctx, head, commit, "the checkin of "+co.label(), s.settings.Vocabulary.againFix())
	if landed {
		c.commit, c.out.Commit = commit, stored
	}
	return landed, err
}

// reads returns the files at head whose content an attempt there reads, beyond
// those of the checkout's base: every file of the document when it rebases; its
// row, which a rebase or a staged row reads, as does one staged during the
// checkin once the commit lands; and for a first checkin the rows its order is
// placed among. config.cue is in the clone already.
func (c *committer) reads(ctx context.Context, head string) ([]treeFile, error) {
	rec := c.co.rec
	t, err := c.stores.repo(c.co.st).tree(ctx, c.co.st.at(head))
	if err != nil {
		return nil, err
	}
	now := t.files(rec)
	rebases, _ := c.rebasing(now)
	var files []treeFile
	if rebases {
		files = slices.AppendSeq(files, maps.Values(now))
	}
	if rec.Kind == kindConfig {
		return files, nil
	}
	if rec.Kind == kindDocument || rebases {
		row, err := docformat.RowPath(rec.ID)
		if err != nil {
			return nil, fmt.Errorf("docstore: %w", err)
		}
		if f, ok := t[row]; ok {
			files = append(files, f)
		}
	}
	if (rec.Kind == kindNew || rec.Kind == kindUnregistered) && !rebases && !stagesOrder(rec) {
		rows, err := t.rowsIn(rec.ext(), storeDir(c.bodyPath()), rec.ID)
		if err != nil {
			return nil, err
		}
		files = slices.AppendSeq(files, maps.Values(rows))
	}
	return files, nil
}

// stagesOrder reports whether the row staged in rec sets the order.
func stagesOrder(rec record) bool {
	if rec.StagedRow == "" {
		return false
	}
	row, err := docformat.DecodeRow([]byte(rec.StagedRow))
	_, staged := row[docformat.FieldOrder]
	return err == nil && staged
}

// rebasing reports whether a checkin at a head that holds now must first rebase
// onto it, and whether from no base: only an earlier write can have put a minted
// id at the head, so nothing there was the base of this edit.
func (c *committer) rebasing(now fileSet) (rebases, fromNothing bool) {
	rec := c.co.rec
	if rec.Kind == kindNew || (rec.Kind == kindUnregistered && now[bodyKey].path != rec.Path) {
		_, held := now[bodyKey]
		return held, true
	}
	return c.moved(now), false
}

// buildDocument checks the edit against head and returns a commit of it. The
// caller holds the repository's lock.
func (c *committer) buildDocument(ctx context.Context, head string) (string, error) {
	s, co, rec := c.stores, c.co, c.co.rec
	cfg, err := s.documentConfig(ctx, co.st, head)
	if err != nil {
		return "", err
	}
	if cfg.Kind.Extension != rec.ext() {
		return "", s.errOtherExtension(co, cfg.Kind.Extension)
	}
	t, err := s.repo(co.st).tree(ctx, co.st.at(head))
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
	switch rebases, fromNothing := c.rebasing(now); {
	case rebases && fromNothing:
		return "", s.rebase(ctx, c, head, now, fileSet{}, nil)
	case rebases:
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
	return c.w.commit(ctx, head, changes, "checkin "+portable(co.st, target))
}

// mergeStaged merges the staged row into the row at head, and returns the row to
// write, or nil when head already holds every staged value. On a conflict the
// staged row is first moved onto head, where the next checkin applies it.
func (c *committer) mergeStaged(ctx context.Context, head string, t tree) (docformat.Row, error) {
	s, co := c.stores, c.co
	if err := s.rowInPlace(co.st, t, co.rec.ID, co.label(), s.settings.Vocabulary.againFix()); err != nil {
		return nil, err
	}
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
		if err := stageRow(&moved, co.st.at(head), now, merged); err != nil {
			return nil, err
		}
		err := s.save(co, func(rec *record) { rec.stagedState = moved.stagedState })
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
	return command(v.MetaSet, "correct the staged metadata", arg(c.co.label()), choice("<field>"), choice("<value>")) + ", then " + v.againFix()
}

// portable is a file's address under the store's real name, which a commit is
// read by on every machine.
func portable(st Store, file string) string {
	st.AddressName = st.Name
	if a := fileAddress(st, file); a != (docaddress.Address{}) {
		return a.String()
	}
	return st.Name + " " + idOf(file)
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
		// A file with no id shares the address, so no move can name it.
		if other == "" {
			return "ask the user to rename the file with no id that is also named " + shown(address) + " " + c.stores.byGit(c.co.st) +
				", then " + v.againFix()
		}
		return command(v.Move, "move "+other, arg(other), choice("<new address>")) + " to give the other one another name, then " + v.againFix()
	}
	return v.getFirst(address) + ": if that document covers the same thing, " + command(v.Discard, "discard this checkout", arg(c.co.dir)) +
		"; otherwise rename the file to " + rec.ID + "-<new name>" + string(rec.ext()) + " and " + v.againFix()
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
// each store in the repository holds, by its own name.
func (c *committer) buildConfig(ctx context.Context, head string, locks map[string]int) (string, error) {
	s, co := c.stores, c.co
	current, err := s.config(ctx, co.st, co.st.at(head))
	if err != nil {
		return "", err
	}
	t, err := s.repo(co.st).tree(ctx, co.st.at(head))
	if err != nil {
		return "", err
	}
	if now := t.files(co.rec); c.moved(now) {
		return "", s.rebase(ctx, c, head, now, c.base, c.baseData)
	}
	// The committed kind stands even when the rest of its config is not valid. One
	// that cannot be read is what this checkin may be correcting.
	next, err := docformat.DecodeConfig(c.files[bodyKey])
	if was, wasErr := docformat.DecodeKind(current); wasErr == nil {
		if kind, kindErr := docformat.DecodeKind(c.files[bodyKey]); kindErr != nil || kind != was {
			return "", s.errKindChanged(was, kind, err)
		}
	}
	if err != nil {
		return "", s.errBadConfig(err.Error()).WithCause(err)
	}
	if next.Name != co.st.Name {
		return "", s.errBadConfig(fmt.Sprintf("name: a store's name never changes, want %q, got %q", co.st.Name, next.Name))
	}
	// A config that does not decode names no driver, and has the default.
	was, err := docformat.DecodeConfig(current)
	if err != nil {
		was = docformat.Config{}
	}
	if driverFor(co.st.Backend, was.Driver) != driverFor(co.st.Backend, next.Driver) && len(locks) > 0 {
		return "", s.errDriverLocked(ctx, co.st, locks)
	}
	return c.w.commit(ctx, head, c.changes(), "store config checkin "+co.st.Name)
}

// errDriverLocked refuses a change of the driver that every lock in the repository
// of st is held through. locks is as for buildConfig. Its fix never offers to
// release a lock, whose holder may still be editing. The caller holds the
// repository's lock.
func (s *Stores) errDriverLocked(ctx context.Context, st Store, locks map[string]int) error {
	reg, err := s.readRegistry()
	if err != nil {
		return err
	}
	peers := reg.inRepo(st.repoKey)
	var holders, stores, tools []string
	for _, name := range sortedKeys(locks) {
		held := "1 lock"
		if locks[name] > 1 {
			held = fmt.Sprintf("%d locks", locks[name])
		}
		store, tool := "store "+shown(name), "the tool for its kind"
		if i := slices.IndexFunc(peers, func(p Store) bool { return p.Name == name }); i >= 0 {
			store = "store " + peers[i].AddressName
			if kind, err := s.kindHeld(ctx, peers[i]); err == nil {
				tool = ""
				if s.foreign(kind) {
					tool = s.settings.Vocabulary.toolFor(kind.Name)
				}
			}
			holders = append(holders, store+" holds "+held)
		} else {
			holders = append(holders, store+", which is not registered here, holds "+held)
		}
		stores = append(stores, store)
		if tool != "" {
			tools = append(tools, "for "+store+", in "+tool)
		}
	}
	fix := "keep the driver as it is, or first have every checkout of " + strings.Join(stores, " and of ") +
		" checked in or discarded on every machine"
	if len(tools) > 0 {
		fix += " (" + strings.Join(tools, "; ") + ")"
	}
	return fault.CodeConflict.New(
		fmt.Sprintf("the driver of store %s cannot change while its repository holds a lock of any store: %s", st.AddressName, strings.Join(holders, ", and ")), fix)
}

// errKindChanged refuses a config that gives a store of kind was the kind next, or
// the zero one for none that can be read. invalid is all that is wrong with the
// config by itself, or nil.
func (s *Stores) errKindChanged(was, next docformat.StoreKind, invalid error) error {
	problem := fmt.Sprintf("kind: a store's kind never changes, want %s", was)
	if next != (docformat.StoreKind{}) {
		problem += ", got " + next.String()
	}
	if invalid != nil {
		problem += "; " + invalid.Error()
	}
	return s.errBadConfig(problem).WithFix("restore the kind in the checkout to the committed one, kind: " + was.String() +
		", and correct whatever else the message names, then " + s.settings.Vocabulary.againFix())
}

func (s *Stores) errBadConfig(problem string) *fault.Error {
	return CodeConfigRejected.New("the checked-out config.cue is not valid: "+problem,
		"correct the file, then "+s.settings.Vocabulary.againFix())
}

func sortedKeys[V any](m map[string]V) []string { return slices.Sorted(maps.Keys(m)) }
