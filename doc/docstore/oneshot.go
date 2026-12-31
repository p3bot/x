package docstore

import (
	"context"
	"fmt"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/doc/docaddress"
	"github.com/p3bot/x/doc/docformat"
	"github.com/p3bot/x/git/githost"
	"github.com/p3bot/x/git/gitlock"
)

// WriteOutcome is how a write to a document ended.
type WriteOutcome string

// The outcomes. A write that failed before it committed has none.
const (
	// WriteCommitted: the change is one commit at the head.
	WriteCommitted WriteOutcome = "committed"
	// WriteStaged: the change waits in the document's checkout for its checkin.
	WriteStaged WriteOutcome = "staged"
	// WriteUnchanged: there was nothing to change, so nothing was written.
	WriteUnchanged WriteOutcome = "unchanged"
)

// Written is the result of a write to a document that takes no checkout. An
// error after the document was found carries it with fault.WithResult. Its
// Commit is then set when the change was committed and only what follows failed.
type Written struct {
	Store Store
	// Address is the document's address, after the write. It is zero for a
	// document never committed, and for a path that has none.
	Address docaddress.Address
	ID      string
	// New is as in Resolution.
	New     bool
	Outcome WriteOutcome
	// Commit is the commit that holds the change, or empty when none was made.
	Commit string
	// Live is the checkout that a staged change waits in, or nil.
	Live *LiveCheckout
	// Notices is as in Resolution, for the stores the write's lookups read.
	Notices []Notice
	Cost    githost.Cost
}

// target is the document that a write names.
type target struct {
	reg registry
	doc Document
	// isNew is Resolution.New.
	isNew bool
	// head is the commit the document was found at.
	head point
	// live is the document's live checkout, or nil.
	live *record
}

func (t target) written() Written {
	return Written{Store: t.doc.Store, Address: t.doc.Address, ID: t.doc.ID, New: t.isNew}
}

// found reports whether the document was found.
func (t target) found() bool { return t.doc.Store.Key != "" }

// target finds the document that in names exactly, and its live checkout. It
// refuses a store that is read-only on this machine, and one whose host rd found
// unreachable. Beside an error it returns the document when that was found, for
// the caller to attach to the error.
func (s *Stores) target(ctx context.Context, rd *reading, in Input) (target, error) {
	var t target
	err := s.withDocument(ctx, rd, in, AcceptExact, func(ses *session, res Resolution) error {
		t = target{reg: ses.reg, doc: *res.Document, isNew: res.New, head: ses.heads[res.Store.Key]}
		return nil
	})
	if err != nil {
		return t, err
	}
	if t.reg.settings(t.doc.Store.Key).readOnly() {
		return t, s.errReadOnlyMachine(t.doc.Store)
	}
	// A host that the search could not reach is not waited for again.
	if err := rd.unavailable(t.doc.Store); err != nil {
		return t, err
	}
	t.live, err = s.liveRecord(ctx, t.doc)
	return t, err
}

// reference finds a document that another document's metadata is to name, or
// that it is to be ordered beside, as accept says.
func (s *Stores) reference(ctx context.Context, rd *reading, in Input, accept Accept) (Document, error) {
	var doc Document
	var isNew bool
	err := s.withDocument(ctx, rd, in, accept, func(_ *session, res Resolution) error {
		doc, isNew = *res.Document, res.New
		return nil
	})
	if err == nil && (isNew || doc.ID == "") {
		err = s.errUnregistered(ctx, doc, isNew)
	}
	return doc, err
}

// errUnregistered refuses a write that needs a committed row or id.
func (s *Stores) errUnregistered(ctx context.Context, doc Document, isNew bool) error {
	v, label := s.settings.Vocabulary, documentLabel(doc)
	if s.foreign(doc.Kind) {
		tool := v.toolFor(doc.Kind.Name)
		if isNew {
			return CodeUnregistered.New(fmt.Sprintf("document %s of kind %s was never checked in", label, doc.Kind.Name),
				"have its checkout checked in with "+tool+", then run the command again")
		}
		return CodeUnregistered.New(fmt.Sprintf("%s, of kind %s, was added outside the store's tools and has no id yet", label, doc.Kind.Name),
			"check it out and check it in with "+tool+", which gives it an id, then run the command again")
	}
	if isNew {
		live, err := s.liveCheckout(doc)
		if err != nil {
			return err
		}
		file := choice("<path>")
		if live != nil {
			file = arg(live.Path)
		}
		return CodeUnregistered.New(fmt.Sprintf("document %s was never checked in", label),
			command(v.Checkin, "check it in", file)+" first, then run the command again; if that checkout lost its lock, "+
				command(v.Discard, "discard it", file)+" and create the document again")
	}
	message := fmt.Sprintf("%s was added outside the store's tools and has no id yet", label)
	// Only a checkout gives an id, whatever the policy.
	var policy docformat.Policy
	err := s.withStore(ctx, doc.Store, func() error {
		at, err := s.siteAtHead(ctx, doc.Store)
		if err == nil {
			policy, err = at.cfg.Policies.Resolve(storeDir(doc.Path))
		}
		return err
	})
	if err != nil && !configUnusable(err) {
		return err
	}
	fix := command(v.Checkout, "check out "+label, arg(label)) + ", then " + command(v.Checkin, "check it in", choice("<path>")) +
		", which gives it an id even with no edit, then run the command again"
	if policy == docformat.PolicyReadonly {
		fix = "the store's policy makes the document read-only, so it cannot get an id yet; ask the user to change the policy"
	}
	return CodeUnregistered.New(message, fix)
}

// site is a store at one head, as a write reads it.
type site struct {
	st   Store
	head string
	tree tree
	cfg  docformat.Config
}

// siteAtHead reads the store at the head of its clone, which holds config.cue
// there. The caller holds the repository's lock.
func (s *Stores) siteAtHead(ctx context.Context, st Store) (site, error) {
	head, err := s.repo(st).head(ctx)
	if err != nil {
		return site{}, fmt.Errorf("store %s: %w", st.AddressName, err)
	}
	return s.siteAt(ctx, st, head)
}

// readSite runs read under the repository's lock at head, a commit the clone holds,
// once the clone also holds the files that reads, when not nil, gives there: a
// hosted store's clone fetches those it lacks in one batch first, with no lock
// held. The caller holds no lock.
func (s *Stores) readSite(ctx context.Context, st Store, head string, reads func(site) ([]treeFile, error), read func(site) error) error {
	return s.fetching(ctx, nil, func() (l lack, err error) {
		err = s.withStore(ctx, st, func() error {
			at, err := s.siteAt(ctx, st, head)
			if err != nil {
				return err
			}
			if reads != nil {
				l, err = s.lacking(ctx, st, func() ([]treeFile, error) { return reads(at) })
				if err != nil || !l.none() {
					return err
				}
			}
			return read(at)
		})
		return l, err
	})
}

// siteAt reads a store of the tool's own kind at head. The caller holds the
// repository's lock.
func (s *Stores) siteAt(ctx context.Context, st Store, head string) (site, error) {
	cfg, err := s.documentConfig(ctx, st, head)
	if err != nil {
		return site{}, err
	}
	t, err := s.repo(st).tree(ctx, st.at(head))
	return site{st: st, head: head, tree: t, cfg: cfg}, err
}

// writable returns the policy of the directory that file is in, and is READONLY
// when that allows no write to what label names.
func (s *Stores) writable(cfg docformat.Config, file, label string) (docformat.Policy, error) {
	policy, err := cfg.Policies.Resolve(storeDir(file))
	if err == nil && policy == docformat.PolicyReadonly {
		err = s.errReadOnlyPolicy(label)
	}
	return policy, err
}

// writePlan is what a one-shot write does at one head. With no changes there is
// nothing to write.
type writePlan struct {
	changes []change
	message string
	// exclusive reports that a policy asks for the document's lock.
	exclusive bool
}

// shotPlan is what a one-shot write checks at each head it is planned on.
type shotPlan struct {
	// reads returns the files at a head whose content plan reads there, beyond
	// config.cue, so that a hosted store's clone fetches them in one batch first.
	// Nil is none.
	reads func(site) ([]treeFile, error)
	// plan checks the write against a head. The caller holds the repository's lock.
	plan func(context.Context, site) (writePlan, error)
}

// oneShot writes one commit to a document with no checkout. Under an exclusive
// policy it holds a command lock meanwhile, which the commit ends.
type oneShot struct {
	stores *Stores
	tgt    target
	p      shotPlan
	w      *branchWriter
	cost   *githost.Cost
	// commit is the commit that landed, or empty.
	commit string
}

// oneShot plans the write at the host's head at each attempt until its commit
// lands. The first attempt plans before any lock, so whatever it refuses, or
// finds nothing to change in, costs no lock and no commit identity. A refused
// write leaves no lock behind. It fills in how the write ended, and brings the
// index up to one that landed: a write whose Commit is set stands whatever the
// error.
func (s *Stores) oneShot(ctx context.Context, rd *reading, tgt target, p shotPlan, out *Written) (err error) {
	o := &oneShot{stores: s, tgt: tgt, p: p, cost: &out.Cost}
	if o.w, err = s.newBranchWriter(ctx, rd, tgt.reg, tgt.doc.Store, o.cost); err != nil {
		return err
	}
	defer func() {
		if o.w.hold != nil && o.commit == "" {
			err = join(err, o.release(ctx))
		}
	}()
	if err := o.w.loop(ctx, "run the command again", o.attempt); err != nil {
		return err
	}
	if o.commit == "" {
		out.Outcome = WriteUnchanged
		return nil
	}
	out.Outcome, out.Commit = WriteCommitted, o.commit
	ctx, cancel := detached(ctx)
	defer cancel()
	if err := join(o.w.unsettled, s.refreshIndex(ctx, tgt.doc.Store)); err != nil {
		return landed("the change is committed as "+o.commit, err, s.settings.Vocabulary.savedFix(tgt.doc.Store))
	}
	return nil
}

func (o *oneShot) label() string { return documentLabel(o.tgt.doc) }

func (o *oneShot) lock(ctx context.Context) error {
	s := o.stores
	if err := s.checkHost(); err != nil {
		return err
	}
	author, err := o.w.signature(ctx)
	if err != nil {
		return err
	}
	hold, cost, err := s.acquire(ctx, o.w.locks, gitlock.KindCommand, o.w.st, o.tgt.doc.ID, o.label(), author)
	o.cost.Add(cost)
	o.w.hold = hold
	return err
}

// release frees the command lock of a write that did not land. It is a
// compare-and-swap from this write's own token and not a release of the hold,
// which refuses to run after the hold's deadline.
func (o *oneShot) release(ctx context.Context) error {
	ctx, cancel := detached(ctx)
	defer cancel()
	res, err := o.w.locks.ForceRelease(ctx, o.w.hold.ID(), o.w.hold.Token(), o.label())
	o.cost.Add(res.Cost)
	switch {
	case hasCode(err, gitlock.CodeLocked):
		// Another holder has it now.
		return nil
	case err == nil && res.Outcome != gitlock.Applied:
		err = fmt.Errorf("whether it was released cannot be told: %w", causeOf(res.Cause))
	}
	if err != nil {
		return fmt.Errorf("the command lock on %s may be held until its limit of %s: %w", o.label(), gitlock.CommandLimit, err)
	}
	return nil
}

// attempt brings the host's head into the clone, plans on it, and submits the
// commit. It reports false when the write must be planned again: another writer
// moved the branch, or the policy there asks for a lock, which it has then
// taken. The head is read before the lock is checked, so a holder's checkin that
// lands after it moves the branch, and the submit loses.
func (o *oneShot) attempt(ctx context.Context) (bool, error) {
	s, w := o.stores, o.w
	head, err := w.head(ctx)
	if err != nil {
		return false, err
	}
	var plan writePlan
	var commit string
	err = s.readSite(ctx, w.st, head, o.p.reads, func(at site) (err error) {
		if plan, err = o.p.plan(ctx, at); err != nil || len(plan.changes) == 0 || (plan.exclusive && w.hold == nil) {
			return err
		}
		commit, err = w.commit(ctx, head, plan.changes, plan.message)
		return err
	})
	switch {
	case err != nil:
		return false, err
	case len(plan.changes) == 0:
		return true, nil
	case commit == "":
		return false, o.lock(ctx)
	}
	if w.hold == nil {
		if err := w.locks.CheckFree(ctx, o.tgt.doc.ID, o.label()); err != nil {
			return false, s.withHolderPath(ctx, w.locks, w.st, o.tgt.doc.ID, hostFailure(w.st, err))
		}
	}
	label := o.label()
	landed, stored, err := w.submit(ctx, head, commit, "the change to "+label,
		command(s.settings.Vocabulary.MetaGet, "read the metadata of "+label, arg(label))+" to see whether it did, and run the command again if not")
	if landed {
		o.commit = stored
	}
	return landed, err
}

// withResult attaches a result to its error.
func withResult[T any](out T, err error) (T, error) {
	if err != nil {
		err = fault.WithResult(err, out)
	}
	return out, err
}

// record returns the Written of a write's result, which Moved and Deleted embed.
func (w Written) record() Written { return w }

// wrote attaches a write's result to its error once the document was found,
// and before that when the write has notices.
func wrote[T interface{ record() Written }](out T, err error) (T, error) {
	if w := out.record(); w.Store.Key == "" && len(w.Notices) == 0 {
		return out, err
	}
	return withResult(out, err)
}
