package docstore

import (
	"context"
	"errors"
	"io/fs"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/p3bot/x/clikit/duration"
	"github.com/p3bot/x/doc/docaddress"
	"github.com/p3bot/x/doc/docformat"
	"github.com/p3bot/x/git/gitlock"
)

// lockInfo is a lock of a store.
type lockInfo = gitlock.Info

// foundCheckout is a checkout on this machine.
type foundCheckout struct {
	rec record
	// stale reports that it is known to have lost its lock or its claim.
	stale bool
	// missing reports that it finished starting and its file is gone.
	missing bool
	// left names what the directory of a missing one still holds.
	left []string
	// lock is the lock it holds, or nil when it holds none or that is not known.
	lock *lockInfo
}

// holder returns the checkout on this machine that a command on the file would
// find in the way, or nil. A document with an id is found by it, one with none by
// its path, and config.cue only by a config checkout. A stale one blocks nothing.
func (e *exam) holder(id, file string) *foundCheckout {
	i := slices.IndexFunc(e.checkouts, func(c foundCheckout) bool {
		switch {
		case c.stale:
			return false
		case file == docformat.ConfigFile:
			return c.rec.Kind == kindConfig
		case id != "":
			return c.rec.ID == id
		}
		return c.rec.Kind == kindUnregistered && c.rec.Path == file
	})
	if i < 0 {
		return nil
	}
	return &e.checkouts[i]
}

// successor returns the live checkout of what the stale checkout rec was of, or
// nil.
func (e *exam) successor(rec record) *foundCheckout {
	switch rec.Kind {
	case kindConfig:
		return e.holder("", docformat.ConfigFile)
	case kindUnregistered:
		if c := e.holder("", rec.Path); c != nil {
			return c
		}
	case kindDocument, kindNew:
	}
	return e.holder(rec.ID, rec.Path)
}

func (e *exam) checkout(s *Stores, rec record) *checkout {
	return &checkout{st: e.st, rec: rec, dir: s.layout.copyDir(e.st.Key, rec)}
}

// checkoutFile is the path that names a checkout in a result: its file, or its
// directory when a result cannot hold the name of its file as it is. Commands
// take either.
func (d *doctor) checkoutFile(e *exam, rec record) string {
	co := e.checkout(d.stores, rec)
	if file := co.file(); shown(file) == file {
		return file
	}
	return co.dir
}

// ifHeld limits action, which changes or ends the checkout at file, to the
// session that holds it. No step can follow it, so action has every step that
// depends on the checkout.
func ifHeld(subject, file, action string) string {
	return subject + " has a checkout at " + file + ": if this session holds it, " + action +
		"; otherwise report it to the user, since another session may be editing it"
}

// finish is how to end a checkout. One that never finished starting can only be
// discarded.
func (d *doctor) finish(rec record, file string) string {
	discard := command(d.vocab.Discard, "discard it", arg(file))
	if rec.Base == "" {
		return discard
	}
	return command(d.vocab.Checkin, "check it in", arg(file)) + " or " + discard
}

// staged says how to run commands that write the row of the document f. In a
// checkout they only stage, so its check-in ends them. One that never finished
// starting refuses them.
func (d *doctor) staged(e *exam, f viewFile, commands ...string) string {
	c := e.holder(f.ID, f.path)
	if c == nil {
		return steps(commands...)
	}
	file := d.checkoutFile(e, c.rec)
	if c.rec.Base == "" {
		commands = slices.Concat([]string{command(d.vocab.Discard, "discard it", arg(file))}, commands)
	} else {
		commands = slices.Concat(commands, []string{command(d.vocab.Checkin, "check it in", arg(file))})
	}
	return ifHeld(e.label(f), file, steps(commands...))
}

// readLocks lists the store's locks when a check needs them, and reports whether
// it did.
func (d *doctor) readLocks(ctx context.Context, e *exam, recs []record) bool {
	// A host that failed is already a result, and is asked nothing more.
	if e.hostErr != nil || d.lost(e) {
		return false
	}
	s := d.stores
	locked := slices.ContainsFunc(recs, func(r record) bool { return r.Token != "" })
	if s.settings.lockAgeWarning() <= 0 && !locked {
		return false
	}
	// The config at the head judged names the driver of every lock there, as a
	// config checkin keeps the driver while the repository has locks.
	var named docformat.Driver
	if e.view != nil && e.view.cfg != nil {
		named = e.view.cfg.Driver
	}
	_, locks, err := s.hostFor(ctx, nil, e.st, named)
	if err == nil {
		e.locks, err = locks.List(ctx)
	}
	if !d.lose(e, err) {
		e.locksErr = err
	}
	return err == nil
}

// judge adds a checkout of the store, unless it ended meanwhile. listed reports
// that the store's locks are known. A checkout that cannot be told to have lost
// its lock or its claim has not.
func (e *exam) judge(s *Stores, rec record, listed bool) {
	found := foundCheckout{rec: rec}
	lost, err := s.lostClaim(e.st.Key, rec)
	// The record that a claim names may be one already found unreadable.
	if err != nil && !slices.ContainsFunc(e.records, func(o error) bool { return o.Error() == err.Error() }) {
		e.records = append(e.records, err)
	}
	if rec.Token != "" && listed {
		i := slices.IndexFunc(e.locks, func(l lockInfo) bool { return l.ID == rec.ID && l.Token == rec.Token })
		if i >= 0 {
			found.lock = &e.locks[i]
		} else {
			lost = true
		}
	}
	_, found.missing, found.left = e.checkout(s, rec).locate()
	if lost || found.missing {
		// A checkout that just ended lost its lock and its files before its record.
		if _, err := s.readRecord(e.st.Key, rec.name()); errors.Is(err, fs.ErrNotExist) {
			return
		}
	}
	found.stale = lost
	e.checkouts = append(e.checkouts, found)
}

// isOld reports whether an age is past the warning, which zero turns off.
func (d *doctor) isOld(age time.Duration) bool {
	limit := d.stores.settings.lockAgeWarning()
	return limit > 0 && age > limit
}

func heldBy(l lockInfo) string {
	if l.Problem != "" {
		return "held by an unknown holder, because " + l.Problem
	}
	return "held by " + shown(l.Holder) + " on " + shown(l.Host)
}

// checkLocks reports each old lock that no checkout on this machine holds.
func (d *doctor) checkLocks(e *exam) []CheckResult {
	var out []CheckResult
	for _, l := range e.locks {
		if !d.isOld(l.Age) || slices.ContainsFunc(e.checkouts, func(c foundCheckout) bool { return c.rec.Token == l.Token }) {
			continue
		}
		subject := e.subject(l.ID)
		problem := "the lock is " + duration.Format(l.Age) + " old, and is " + heldBy(l)
		fix := "report it to the user, since only the user decides whether to force-release it"
		elsewhere := docaddress.IsID(l.ID) && d.foreign(e)
		if elsewhere {
			fix += ", as that ends an edit there; only if the user decides so, have the lock of " + l.ID + " released by " + d.vocab.toolFor(e.kind.Name)
		}
		creating := slices.ContainsFunc(e.checkouts, func(c foundCheckout) bool { return c.rec.ID == l.ID && c.rec.Kind != kindDocument })
		if e.view != nil {
			if docs := e.view.byID(l.ID); len(docs) > 0 {
				subject = e.label(docs[0])
			} else if !creating {
				problem += "; its id names no document"
				if !elsewhere {
					fix += ": " + d.releaseFix(e, l.ID)
				}
			}
		}
		out = append(out, warning(CheckOldLock, subject, problem, fix))
	}
	return out
}

// releaseFix is how to end a lock by its id, unless the tool for another kind
// releases it.
func (d *doctor) releaseFix(e *exam, id string) string {
	if !docaddress.IsID(id) {
		return "no command can name it, so it is removed by deleting the ref refs/locks/" + e.st.Name + "/" + shown(id) + " " + d.byGit(e)
	}
	return d.onDocuments(e, steps(append(d.obstacles(e, ""), command(d.vocab.LockRelease, "force-release the lock of "+id, arg(id)))...))
}

// checkCheckouts reports each checkout that cannot be checked in as it is, and
// each other one that is old.
func (d *doctor) checkCheckouts(e *exam) []CheckResult {
	var out []CheckResult
	for _, c := range e.checkouts {
		elsewhere := c.rec.Kind != kindConfig && d.foreign(e)
		file, age := d.checkoutFile(e, c.rec), d.stores.age(c.rec)
		files := ""
		switch {
		case c.rec.Base == "":
			files = ", and it never finished starting, so its files are not whole"
		case c.missing:
			files = ", and its file is gone"
			if len(c.left) > 0 {
				files = ", and it has no file of that name, but its directory still holds " + shownNames(c.left)
			}
		}
		switch {
		case c.stale && elsewhere:
			out = append(out, warning(CheckStaleCheckout, e.checkoutSubject(c.rec),
				"the checkout at "+file+" lost its lock, or another checkout took its place"+files, d.staleElsewhere(e)))
		case c.stale:
			out = append(out, warning(CheckStaleCheckout, e.checkoutSubject(c.rec),
				"the checkout at "+file+" lost its lock, or another checkout took its place"+files, d.staleFix(e, c, file)))
		case c.missing:
			problem := "the file of the checkout at " + file + " is gone"
			if len(c.left) > 0 {
				problem = "the checkout at " + file + " has no file of that name, but its directory still holds " + shownNames(c.left)
			}
			if c.rec.Kind == kindNew {
				problem += ", and its text was never checked in"
			}
			if c.lock != nil {
				problem += "; the checkout still has its lock, " + heldBy(*c.lock)
			}
			end := command(d.vocab.Discard, "discard the checkout", arg(file))
			if elsewhere {
				end = "end it in " + d.vocab.toolFor(e.kind.Name) + ", whose checks give the exact commands"
			}
			subject := e.checkoutSubject(c.rec)
			out = append(out, warning(CheckMissingCheckout, subject, problem, ifHeld(subject, file, d.missingAction(e, c, end))))
		case d.isOld(age):
			problem := "the checkout at " + file + " is " + duration.Format(age) + " old"
			if c.lock != nil {
				problem += ", with its lock " + heldBy(*c.lock)
			}
			fix := d.oldFix(e, c.rec, file)
			if elsewhere {
				fix = d.oldElsewhere(e, c.rec)
			}
			out = append(out, warning(CheckOldCheckout, e.checkoutSubject(c.rec), problem+files, fix))
		}
	}
	return out
}

// staleElsewhere is staleFix for a document checkout in a store of another kind,
// whose tool alone can say how to keep the edit.
func (d *doctor) staleElsewhere(e *exam) string {
	return "its edit may exist nowhere else, so do not end it before that is settled: for how to keep the edit or end the checkout, run the checks of " +
		d.vocab.toolFor(e.kind.Name)
}

// oldElsewhere is oldFix for a document checkout in a store of another kind.
func (d *doctor) oldElsewhere(e *exam, rec record) string {
	choices := "check it in or discard it"
	if rec.Base == "" {
		choices = "discard it"
	}
	return "report it to the user, since only the user decides whether to " + choices + "; only as the user then decides, act on it in " +
		d.vocab.toolFor(e.kind.Name) + ", whose checks give the exact commands"
}

// missingAction is what the holder of a checkout whose file is gone can do. end
// is how to end it.
func (d *doctor) missingAction(e *exam, c foundCheckout, end string) string {
	action := e.checkout(d.stores, c.rec).restoreOr(c.left, end)
	if c.rec.StagedRow != "" {
		action += "; ending it also drops the metadata staged in it"
	}
	return action
}

func shownNames(names []string) string {
	out := make([]string, len(names))
	for i, name := range names {
		out[i] = shown(name)
	}
	return strings.Join(out, ", ")
}

func (e *exam) checkoutSubject(rec record) string {
	if e.view != nil {
		if docs := e.view.byID(rec.ID); len(docs) > 0 {
			return e.label(docs[0])
		}
	}
	if rec.Kind == kindNew {
		return e.subject(rec.ID)
	}
	if a := plainAddress(e.st, rec.Path); rec.Kind != kindConfig && a != "" {
		return a
	}
	return e.subject(rec.Path)
}

func (d *doctor) oldFix(e *exam, rec record, file string) string {
	discard := command(d.vocab.Discard, "discard it", arg(file))
	if rec.Base == "" {
		return "report it to the user, since only the user decides whether to discard it: " + discard
	}
	edited := e.headPath(rec)
	if rec.Kind == kindConfig {
		edited = ""
	}
	checkin := steps(append(d.obstacles(e, edited), command(d.vocab.Checkin, "check it in", arg(file)))...)
	if rec.Kind != kindConfig {
		checkin = d.onDocuments(e, checkin)
	}
	switch rec.Kind {
	case kindNew:
		// No committed document has this checkout's name alone, so no other
		// result says how to settle it. The name is the file in the checkout.
		if d.newNameTaken(e, rec) {
			checkin = "rename the file in the checkout to " + rec.ID + "-<new name>" + string(rec.ext()) + ", since another file has its name, then " + checkin
		}
	case kindDocument, kindUnregistered:
		if f, ok := e.fileOf(rec); ok && e.sharesName(f) {
			checkin = settleName + ", then " + checkin
		}
	case kindConfig:
	}
	return "report it to the user, since only the user decides whether to check it in or discard it: to check it in, " +
		checkin + "; to discard it, " + discard
}

// newNameTaken reports that checking in a new document would be refused because
// another file in its directory already has the name of the file in the checkout.
func (d *doctor) newNameTaken(e *exam, rec record) bool {
	base := filepath.Base(e.checkout(d.stores, rec).file())
	c := rec.ext().Classify(base)
	name := c.Name
	if c.Class != docformat.ClassDocument {
		name = rec.ext().Stem(base)
	}
	return e.takenName(path.Dir(rec.Path), name, rec.ID)
}

// fileOf returns the view file a checkout is of.
func (e *exam) fileOf(rec record) (viewFile, bool) {
	if e.view == nil {
		return viewFile{}, false
	}
	for _, f := range e.view.docs {
		switch rec.Kind {
		case kindUnregistered:
			if f.path == rec.Path && f.Class == docformat.ClassUnregistered {
				return f, true
			}
		case kindDocument:
			if f.ID == rec.ID {
				return f, true
			}
		case kindNew, kindConfig:
		}
	}
	return viewFile{}, false
}

// staleFix keeps the edit of a checkout, which exists nowhere else, before it is
// discarded.
func (d *doctor) staleFix(e *exam, c foundCheckout, file string) string {
	rec := c.rec
	discard := command(d.vocab.Discard, "discard it", arg(file))
	staged, ok := d.stagedNote(e, rec, false)
	if !ok {
		return staged.note
	}
	if rec.Base == "" || c.missing {
		var before []string
		if len(c.left) > 0 {
			before = append(before, e.checkout(d.stores, rec).copyOut())
		}
		if staged.note != "" {
			before = append(before, staged.note, "report it to the user")
		}
		return steps(append(before, discard)...)
	}
	if rec.Kind != kindConfig && e.kind.Name == "" && e.configErr != nil {
		unneeded := discard
		if staged.note != "" {
			unneeded += ", which also drops the metadata staged in it"
		}
		return "if the edit is not needed, " + unneeded + "; if it is, correct the store's config.cue, as its own result says, then run the checks again for how to keep it"
	}
	fix := d.staleEditFix(e, rec, staged, file, discard)
	if rec.Kind != kindConfig {
		return d.onDocuments(e, fix)
	}
	return fix
}

// staleEditFix is staleFix for a checkout whose files are whole.
func (d *doctor) staleEditFix(e *exam, rec record, staged stagedMeta, file, discard string) string {
	see := command(d.vocab.Diff, "compare it with its base", arg(file)) + " to see its edit"
	if staged.note != "" {
		see += ", and " + staged.note
	}
	// anew is what to do with the edit once again has checked out a new copy.
	anew := func(again ...string) string {
		return steps(append(again, staged.apply("the edit", "the new copy"), command(d.vocab.Checkin, "check it in", choice("<path>")), discard)...)
	}
	if f, ok := e.fileOf(rec); ok && e.sharesName(f) {
		see = settleName + "; " + see
	}
	other := e.successor(rec)
	if rec.Kind == kindConfig {
		again := command(d.vocab.ConfigCheckout, "check out the store's config.cue", arg(e.st.AddressName))
		if other != nil {
			return see + d.moveEdit(e, other, staged, e.subject(docformat.ConfigFile), d.obstacles(e, ""), again, discard)
		}
		return see + "; if the edit is not needed, " + discard + "; if it is, " +
			anew(append(d.obstacles(e, ""), again+" to get the current content")...)
	}
	label, first, held := d.current(e, rec)
	if !held {
		with := "that text"
		if staged.note != "" {
			with += " and the noted metadata" + staged.rest()
		}
		create := steps(append(d.obstacles(e, rec.Path), "create the document again with "+with)...)
		return see + "; the store holds no such document, so if the edit is still needed, " + create + "; then " + discard
	}
	if label == "" {
		again := steps(d.renameFix(e, e.subject(rec.Path)), command(d.vocab.Checkout, "check it out", choice("<new address>")))
		if other != nil {
			return see + d.moveEdit(e, other, staged, e.subject(rec.Path), first, again, discard)
		}
		return see + "; if the edit is not needed, " + discard + "; if it is, once the document is free, " + anew(append(first, again)...)
	}
	see += ", and " + command(d.vocab.Get, "read "+label, arg(label)) + " to read the current content"
	again := command(d.vocab.Checkout, "check the document out again", arg(label))
	if other != nil {
		return see + d.moveEdit(e, other, staged, label, first, again, discard)
	}
	return see + "; if the edit is not needed, " + discard + "; if it is, once the document is free, " + anew(append(first, again)...)
}

// moveEdit is the rest of a stale checkout's fix when another checkout, other,
// has taken its place: the edit goes to that one. again checks out anew, which
// works only once other is gone.
func (d *doctor) moveEdit(e *exam, other *foundCheckout, staged stagedMeta, subject string, first []string, again, discard string) string {
	file := d.checkoutFile(e, other.rec)
	action := []string{staged.apply("the edit", "that copy"), command(d.vocab.Checkin, "check it in", arg(file)), discard}
	if other.rec.Base == "" {
		action = []string{command(d.vocab.Discard, "discard it", arg(file)), again, staged.apply("the edit", "the new copy"),
			command(d.vocab.Checkin, "check it in", choice("<path>")), discard}
	}
	return "; if the edit is not needed, " + discard + "; if it is, " +
		steps(append(first, ifHeld(subject, file, steps(action...)))...)
}

// current returns what names a checkout's document as the store now holds it, and
// what must change before it can be checked out. held is false when the store
// holds no such document. label is empty for an unregistered document that has no
// address, which no command can name.
func (d *doctor) current(e *exam, rec record) (label string, first []string, held bool) {
	if e.view == nil {
		label = plainAddress(e.st, rec.Path)
		// Nothing but its checkout holds the id minted for an unregistered one.
		if label == "" && rec.Kind != kindUnregistered {
			label = rec.ID
		}
		return label, d.obstacles(e, rec.Path), rec.Kind != kindNew
	}
	if docs := e.view.byID(rec.ID); len(docs) > 0 {
		label, first = d.target(e, docs[0])
		return label, first, true
	}
	i := slices.IndexFunc(e.view.docs, func(f viewFile) bool {
		return f.Class == docformat.ClassUnregistered && rec.Kind == kindUnregistered && f.path == rec.Path
	})
	if i < 0 {
		return "", nil, false
	}
	return e.view.docs[i].address, d.obstacles(e, rec.Path), true
}
