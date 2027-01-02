package docstore

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/p3bot/x/clikit/duration"
	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/doc/docaddress"
	"github.com/p3bot/x/doc/docformat"
	"github.com/p3bot/x/git/gitcli"
	"github.com/p3bot/x/git/githost"
	"github.com/p3bot/x/git/gitlock"
)

// CheckoutInfo identifies a checkout.
type CheckoutInfo struct {
	Store Store
	// Address is the document's address where the checkout was made, or last
	// rebased. It is zero for a config checkout, for a document never committed,
	// which has none yet, and for a file whose path cannot be written as one.
	Address docaddress.Address
	// ID is the document's id, or empty for a config checkout.
	ID   string
	Ckid string
	// Config reports a checkout of the store's config.cue.
	Config bool
	// New reports a document that was never committed.
	New bool
	// Path is the absolute path of the file to edit. Any path in its directory
	// names the checkout.
	Path string
}

func (co *checkout) info() CheckoutInfo {
	info := CheckoutInfo{
		Store: co.st, ID: co.rec.ID, Ckid: co.rec.Ckid, Path: co.file(),
		Config: co.rec.Kind == kindConfig, New: co.rec.Kind == kindNew,
	}
	if !info.Config && !info.New {
		info.Address = fileAddress(co.st, co.rec.Path)
	}
	return info
}

// Checkout is a checkout that has started.
type Checkout struct {
	CheckoutInfo
	// Policy is the document's lock policy, or empty for a config checkout.
	Policy docformat.Policy
	// Base is the commit the copy was made from.
	Base string
	// ByFragment is as in Resolution.
	ByFragment bool
	// Notices is as in Resolution, for the stores searched for the document.
	Notices []Notice
	Cost    githost.Cost
}

// Checkout copies the document that in names, with its attachments, to where
// an agent can edit it, and under an exclusive policy takes its lock. It is
// CHECKED_OUT while another checkout on this machine edits the document, and
// LOCKED while one elsewhere does.
//
// The document is found through the index, as a read finds it, and checked
// out from the head of its store's host. An error carries the Checkout, with its
// notices, with fault.WithResult when it has any.
func (s *Stores) Checkout(ctx context.Context, in Input) (Checkout, error) {
	rd := newReading()
	out, err := s.checkoutFound(ctx, rd, in)
	out.Notices = rd.notices
	return out, carry(err, out, out.Notices)
}

func (s *Stores) checkoutFound(ctx context.Context, rd *reading, in Input) (Checkout, error) {
	var res Resolution
	err := s.withDocument(ctx, rd, in, AcceptFind, func(_ *session, found Resolution) error {
		res = found
		return nil
	})
	if err != nil {
		return Checkout{}, err
	}
	// A host that the search could not reach is not waited for again.
	if err := rd.unavailable(res.Store); err != nil {
		return Checkout{}, err
	}
	doc := *res.Document
	if res.New {
		live, err := s.liveCheckout(doc)
		if err != nil {
			return Checkout{}, err
		}
		if live != nil {
			return Checkout{}, s.errCheckedOut("document "+doc.ID+" is being created in a checkout on this machine", *live)
		}
	}
	kind := kindDocument
	if doc.ID == "" {
		kind = kindUnregistered
	}
	out, err := s.start(ctx, rd, res.Store, record{Kind: kind, ID: doc.ID, Path: doc.Path}, nil, nil)
	out.ByFragment = res.ByFragment
	return out, err
}

// CheckoutConfig copies a store's config.cue to where an agent can edit it,
// whether or not it is valid. It takes no lock, and is CHECKED_OUT while
// another checkout on this machine edits it.
func (s *Stores) CheckoutConfig(ctx context.Context, store string) (Checkout, error) {
	reg, err := s.loadRegistry(ctx)
	if err != nil {
		return Checkout{}, err
	}
	st, err := s.findStore(reg, store)
	if err != nil {
		return Checkout{}, err
	}
	return s.start(ctx, nil, st, record{Kind: kindConfig, Path: docformat.ConfigFile}, nil, nil)
}

// Create starts a checkout of a document that does not exist yet, at an exact
// new address, holding what Kind.NewDocument gives for it. Nothing is committed before its checkin, and
// until then only its id names it. meta is its first metadata, read and checked
// as MetaSet and MetaAdd do theirs before anything is made, so that a value for a
// list or relation field is split at its commas, and staged in the checkout.
func (s *Stores) Create(ctx context.Context, address string, meta ...FieldValue) (Checkout, error) {
	rd := newReading()
	res, err := s.resolveNew(ctx, rd, address)
	if err != nil {
		return Checkout{}, err
	}
	var content []byte
	if s.kind.NewDocument != nil {
		content = s.kind.NewDocument(res.Address)
	}
	return s.createDocument(ctx, rd, res, content, meta)
}

// CreateWithBody is Create with the whole document given, checked in at once, so
// that one commit holds the body and the metadata, whose list and relation values
// are split at their commas too. An empty body is DOCUMENT_EMPTY, and starts no
// checkout. A checkin that is refused keeps the checkout, and its error carries
// the CheckedIn with fault.WithResult, as Checkin's does.
func (s *Stores) CreateWithBody(ctx context.Context, address string, body []byte, meta ...FieldValue) (CheckedIn, error) {
	rd := newReading()
	res, err := s.resolveNew(ctx, rd, address)
	if err != nil {
		return CheckedIn{}, err
	}
	if len(body) == 0 {
		return CheckedIn{}, CodeDocumentEmpty.New("the text given for "+res.Address.String()+" is empty", "give the document's text")
	}
	co, err := s.createDocument(ctx, rd, res, body, meta)
	if err != nil {
		return CheckedIn{}, err
	}
	out, err := s.checkin(ctx, rd, co.Path)
	out.Notices = rd.notices
	out.Cost.Add(co.Cost)
	if out.Ckid == "" {
		out.CheckoutInfo = co.CheckoutInfo
	}
	if err != nil {
		return out, fault.WithResult(err, out)
	}
	return out, nil
}

func (s *Stores) createDocument(ctx context.Context, rd *reading, res Resolution, body []byte, meta []FieldValue) (Checkout, error) {
	return s.start(ctx, rd, res.Store, record{Kind: kindNew, Path: res.Address.Path() + string(res.Kind.Extension)}, body, meta)
}

// starter starts one checkout.
type starter struct {
	*checkout
	stores *Stores
	rd     *reading
	locks  *gitlock.Locks
	author gitcli.Signature
	hold   *gitlock.Hold
	cost   githost.Cost
	// meta is the metadata given to a new document, until the first plan
	// checks it and stages it in the record.
	meta []FieldValue
}

// startPlan is what a checkout starts from at one head.
type startPlan struct {
	head   string
	policy docformat.Policy
	files  fileSet
	// row is the document's row at head, or the zero treeFile for none.
	row treeFile
}

// start makes a checkout of rec, whose body is body and whose metadata is meta
// for a new document. A read-only machine is refused before the host is set
// up. Once its record exists, a failure takes back every step, and a process
// that dies leaves a checkout that Discard ends. The checkout's notices are
// rd's, or those of its own reading when rd is nil.
func (s *Stores) start(ctx context.Context, rd *reading, st Store, rec record, body []byte, meta []FieldValue) (_ Checkout, err error) {
	if rd == nil {
		rd = newReading()
	}
	reg, err := s.loadRegistry(ctx)
	if err != nil {
		return Checkout{}, err
	}
	if !reg.has(st.Key) {
		return Checkout{}, errForgotten(st.Key)
	}
	b := &starter{stores: s, rd: rd, checkout: s.checkout(reg, st, rec), meta: meta}
	if b.settings.readOnly() {
		return Checkout{}, s.errReadOnlyMachine(st)
	}
	if _, b.locks, err = s.hostOf(ctx, rd, st); err != nil {
		return Checkout{}, err
	}
	plan, err := b.plan(ctx)
	if err != nil {
		return Checkout{}, err
	}
	if plan.policy == docformat.PolicyExclusive {
		if err := b.prepareLock(ctx, reg); err != nil {
			return Checkout{}, err
		}
	}

	defer func() {
		if err != nil && b.rec.Ckid != "" {
			err = b.abandon(ctx, err)
		}
	}()
	if err := b.claim(ctx); err != nil {
		return Checkout{}, err
	}
	// The head is read after the lock, since a holder's checkin can land before
	// its lock is free. A policy that became exclusive meanwhile starts again
	// from there.
	for {
		if plan.policy == docformat.PolicyExclusive && b.hold == nil {
			if err := b.lock(ctx, reg); err != nil {
				return Checkout{}, err
			}
		}
		if plan, err = b.plan(ctx); err != nil {
			return Checkout{}, err
		}
		if plan.policy != docformat.PolicyExclusive || b.hold != nil {
			break
		}
	}
	if err := b.copy(ctx, plan, body); err != nil {
		return Checkout{}, err
	}
	return Checkout{CheckoutInfo: b.info(), Policy: plan.policy, Base: plan.head, Notices: rd.notices, Cost: b.cost}, nil
}

// plan brings the host's head into the clone, refuses a checkout it does not
// allow, and updates the record to it. The first call mints the id of a document
// that has none, and stages a new document's metadata, checked at its head.
func (b *starter) plan(ctx context.Context) (plan startPlan, err error) {
	s := b.stores
	at, err := s.bringHead(ctx, b.rd, b.st)
	if err != nil {
		return startPlan{}, err
	}
	plan.head = at.head
	err = s.withStore(ctx, b.st, func() error {
		head := b.st.at(plan.head)
		t, err := s.repo(b.st).tree(ctx, head)
		if err != nil {
			return err
		}
		if b.rec.Kind == kindConfig {
			plan.files = t.files(b.rec)
			_, err := s.config(ctx, b.st, head)
			return err
		}
		cfg, err := s.documentConfig(ctx, b.st, plan.head)
		if err != nil {
			return err
		}
		if b.rec.ID == "" {
			if err := b.mintID(t); err != nil {
				return err
			}
		}
		plan.files = t.files(b.rec)
		found, held := plan.files[bodyKey]
		switch {
		case b.rec.Kind == kindNew:
			if err := s.checkName(b.st, t, b.rec.Path, b.rec, s.createNameFix); err != nil {
				return err
			}
		case !held || (b.rec.Kind == kindUnregistered && found.path != b.rec.Path):
			return fault.CodeNotFound.New(fmt.Sprintf("%s changed at the head while it was being checked out", b.label()), "run the command again")
		default:
			b.rec.Path = found.path
		}
		if b.rec.Kind != kindNew {
			row, err := docformat.RowPath(b.rec.ID)
			if err != nil {
				return fmt.Errorf("docstore: %w", err)
			}
			plan.row = t[row]
		}
		plan.policy, err = s.writable(cfg, b.rec.Path, fileAddress(b.st, b.rec.Path).String())
		return err
	})
	if err != nil || b.meta == nil {
		return plan, err
	}
	// Outside the repository's lock: a relation's target is resolved like a read.
	if b.rec.stagedState, err = s.initialRow(ctx, b.st, plan.head, b.meta); err != nil {
		return plan, err
	}
	b.meta = nil
	return plan, nil
}

// mintID gives the document an id that the head does not hold, and a new
// document the filename that starts with it.
func (b *starter) mintID(t tree) error {
	for range mintAttempts {
		id, err := docformat.MintID(b.stores.rand)
		if err != nil {
			return fmt.Errorf("docstore: %w", err)
		}
		if t.holdsID(id) {
			continue
		}
		b.rec.ID = id
		if b.rec.Kind == kindNew {
			b.rec.Path = path.Join(path.Dir(b.rec.Path), id+"-"+path.Base(b.rec.Path))
		}
		return nil
	}
	return errors.New("docstore: every new document id is already taken, so the random source may be repeating itself")
}

// checkName is NAME_TAKEN when another document beside the one at file has its
// name. fix words the remedy from their shared address and the other's id, which
// is empty for an unregistered one.
func (s *Stores) checkName(st Store, t tree, file string, rec record, fix func(address, other string) string) error {
	self := ""
	if rec.Kind == kindUnregistered {
		self = rec.Path
	}
	other, taken := t.named(extOf(file), path.Dir(file), extOf(file).Classify(file).Name, rec.ID, self)
	if !taken {
		return nil
	}
	name := fileAddress(st, file).String()
	return CodeNameTaken.New("another document is already named "+name, fix(name, idOf(other.path)))
}

// prepareLock finds what a lock records of its holder, so that a checkout that
// cannot take one is refused before it leaves anything.
func (b *starter) prepareLock(ctx context.Context, reg registry) (err error) {
	if err := b.stores.checkHost(); err != nil {
		return err
	}
	b.author, err = b.stores.identity(ctx, reg, b.st)
	return err
}

// claim creates the checkout's record and takes its claims. A claim is taken
// from another checkout only when that one recorded a lock it no longer holds.
func (b *starter) claim(ctx context.Context) error {
	s := b.stores
	var stale *record
	for {
		var blocker *record
		err := s.withStore(ctx, b.st, func() (err error) {
			blocker, err = s.tryClaim(b.checkout, stale)
			return err
		})
		if err != nil || blocker == nil {
			return err
		}
		if blocker.Token != "" {
			held, err := s.holdsLock(ctx, b.st, b.locks, *blocker)
			if err != nil {
				return err
			}
			if !held {
				stale = blocker
				continue
			}
		}
		return s.errCheckedOut(b.label()+" has a checkout on this machine", *s.live(b.st, *blocker))
	}
}

// holdsLock reports whether the lock a checkout recorded is still its own.
func (s *Stores) holdsLock(ctx context.Context, st Store, locks *gitlock.Locks, rec record) (bool, error) {
	cur, held, err := locks.Read(ctx, rec.ID)
	if err != nil {
		return false, fmt.Errorf("read the lock of %s: %w", rec.ID, hostFailure(st, err))
	}
	return held && cur.Token == rec.Token, nil
}

func (b *starter) lock(ctx context.Context, reg registry) error {
	s := b.stores
	if b.author == (gitcli.Signature{}) {
		if err := b.prepareLock(ctx, reg); err != nil {
			return err
		}
	}
	hold, cost, err := s.acquire(ctx, b.locks, gitlock.KindCheckout, b.st, b.rec.ID, b.label(), b.author)
	b.cost.Add(cost)
	b.hold = hold
	if err != nil {
		return err
	}
	return s.withStore(ctx, b.st, func() error {
		return s.save(b.checkout, func(rec *record) { rec.Token = hold.Token() })
	})
}

// withHolderPath adds to a LOCKED error the path of the checkout that holds the
// lock, when it is on this machine.
func (s *Stores) withHolderPath(ctx context.Context, locks *gitlock.Locks, st Store, id string, err error) error {
	if !hasCode(err, gitlock.CodeLocked) {
		return err
	}
	cur, held, readErr := locks.Read(ctx, id)
	recs, recErr := s.records(st.Key)
	if readErr != nil || recErr != nil {
		return join(err, join(readErr, recErr))
	}
	i := slices.IndexFunc(recs, func(r record) bool { return held && r.ID == id && r.Token == cur.Token })
	if i < 0 {
		return err
	}
	return amend(err, [2]string{"checkout_path", s.live(st, recs[i]).Path})
}

// copy writes the checkout's files, the body first, and then records the head
// as its base, which marks it whole. A hosted store's clone first fetches what
// it lacks of them and of the row, in one batch: a staged row is compared with
// the row at the base, which must be readable with the host down.
func (b *starter) copy(ctx context.Context, plan startPlan, body []byte) error {
	s := b.stores
	return s.fetching(ctx, nil, func() (l lack, err error) {
		err = s.withStore(ctx, b.st, func() error {
			contents := map[string][]byte{bodyKey: body}
			if b.rec.Kind != kindNew {
				l, err = s.lacking(ctx, b.st, func() ([]treeFile, error) {
					files := slices.Collect(maps.Values(plan.files))
					if plan.row.path != "" {
						files = append(files, plan.row)
					}
					return files, nil
				})
				if err != nil || !l.none() {
					return err
				}
				if contents, err = s.repo(b.st).contents(ctx, plan.files); err != nil {
					return fmt.Errorf("read %s: %w", b.label(), err)
				}
			}
			// Discard may have ended this checkout, whose directory must not come back.
			if _, err := s.readRecord(b.st.Key, b.rec.name()); errors.Is(err, fs.ErrNotExist) {
				return s.errEnded(b.dir)
			} else if err != nil {
				return err
			}
			// bodyKey sorts first.
			for _, key := range sortedKeys(contents) {
				name := key
				if key == bodyKey {
					name = path.Base(b.rec.Path)
				}
				if err := s.writeCopy(filepath.Join(b.dir, name), contents[key], s.mode(b.rec)); err != nil {
					return orOtherRoot(err)
				}
			}
			file := b.rec.Path
			return s.save(b.checkout, func(rec *record) {
				rec.Path = file
				rec.Base, rec.BaseDir = plan.head, b.st.Directory
				rec.RowBase, rec.RowBaseDir = rec.Base, rec.BaseDir
			})
		})
		return l, err
	})
}

// cleanupTimeout bounds what must still be done once an operation's context has
// ended.
const cleanupTimeout = 30 * time.Second

// detached returns a context for what must still be done, which ctx's end does
// not stop.
func detached(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
}

// abandon takes back a checkout that failed to start, and returns cause with
// what could not be taken back.
func (b *starter) abandon(ctx context.Context, cause error) error {
	ctx, cancel := detached(ctx)
	defer cancel()
	if b.hold != nil {
		res, err := b.hold.Release(ctx)
		if err == nil && res.Outcome != gitlock.Applied {
			err = fmt.Errorf("whether it was released cannot be told: %w", res.Cause)
		}
		if err != nil && !hasCode(err, gitlock.CodeFenced) {
			v := b.stores.settings.Vocabulary
			cause = join(cause, fmt.Errorf("the lock on %s may still be held (%w); ask the user whether to %s", b.label(), err,
				command(v.LockRelease, "force-release it", arg(b.label()))))
		}
	}
	_, err := b.stores.end(ctx, b.checkout)
	return join(cause, err)
}

func (s *Stores) errCheckedOut(message string, live LiveCheckout) *fault.Error {
	return CodeCheckedOut.New(message, s.settings.Vocabulary.checkedOutFix()).WithDetails(live.details()...)
}

// details is what Vocabulary.checkedOutFix has reported to the user.
func (l LiveCheckout) details() [][2]string {
	return [][2]string{{"checkout_path", l.Path}, {"age", duration.Format(l.Age)}}
}

func (s *Stores) errReadOnlyMachine(st Store) *fault.Error {
	return CodeReadOnly.New(fmt.Sprintf("store %s is set read-only on this machine", st.AddressName),
		s.settings.Vocabulary.readOnlyMachineFix(st.AddressName))
}

func (s *Stores) errReadOnlyPolicy(label string) *fault.Error {
	return CodeReadOnly.New(fmt.Sprintf("the store's policy makes %s read-only", label),
		"ask the user to change the policy, and keep any checkout until they decide, since a discard loses its edits")
}

func (s *Stores) createNameFix(address, _ string) string {
	return command(s.settings.Vocabulary.Get, "read "+address, arg(address)) + " to see whether it covers the same thing, or choose another name"
}

// CheckoutStatus is one of this machine's checkouts, as ListCheckouts finds it.
type CheckoutStatus struct {
	CheckoutInfo
	// Stale reports that the checkout lost its lock or its claim, so it blocks
	// nothing and its checkin is refused or must first be rebased.
	Stale bool
	// StaleErr is why it could not be told whether the checkout is stale, or
	// nil. Stale is then false and means nothing, and the checkout must be
	// treated as live.
	StaleErr error
	// Unfinished reports a checkout that died while starting. Its files are not
	// whole, and Path is its directory.
	Unfinished bool
	// Missing reports a checkout that finished starting and has lost its document
	// file, or its config.cue. Path is where the file was. The checkout blocks
	// others as before, and may be Stale too.
	Missing bool
	// KindErr is why only a discard works on the checkout of a document: the kind of
	// its store cannot be read, or is defined otherwise than the tool's own. It is
	// nil for a config checkout.
	KindErr error
	Started time.Time
	Age     time.Duration
}

// ListCheckouts returns the checkouts on this machine, oldest first: of the config
// of every store, and of the documents of each store that is not known to be of
// another kind than the tool's. It changes nothing. A checkout whose staleness cannot
// be told is listed with its StaleErr. The call fails when the registry or a
// store's checkout records cannot be read, and when ctx ends.
func (s *Stores) ListCheckouts(ctx context.Context) ([]CheckoutStatus, error) {
	reg, err := s.loadRegistry(ctx)
	if err != nil {
		return nil, err
	}
	var out []CheckoutStatus
	for _, st := range reg.stores {
		recs, err := s.records(st.Key)
		if err != nil {
			return nil, err
		}
		var kindErr error
		foreign := false
		if slices.ContainsFunc(recs, func(r record) bool { return r.Kind != kindConfig }) {
			kind, err := s.kindNow(ctx, st)
			if ctx.Err() != nil {
				return nil, context.Cause(ctx)
			}
			if foreign = err == nil && s.foreign(kind); err == nil {
				err = s.refuseMismatch(st, kind)
			}
			kindErr = err
		}
		for _, rec := range recs {
			if foreign && rec.Kind != kindConfig {
				continue
			}
			stale, err := s.stale(ctx, st, rec)
			if err != nil {
				if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
					return nil, err
				}
				stale, err = false, fmt.Errorf("store %s: %w", st.AddressName, err)
			}
			co := s.checkout(reg, st, rec)
			_, missing, _ := co.locate()
			if missing {
				if _, err := s.readRecord(st.Key, rec.name()); errors.Is(err, fs.ErrNotExist) {
					continue
				}
			}
			reason := kindErr
			if rec.Kind == kindConfig {
				reason = nil
			}
			out = append(out, CheckoutStatus{
				KindErr: reason, CheckoutInfo: co.info(), Stale: stale, StaleErr: err, Unfinished: rec.Base == "", Missing: missing,
				Started: rec.Started, Age: s.age(rec),
			})
		}
	}
	slices.SortStableFunc(out, func(a, b CheckoutStatus) int { return a.Started.Compare(b.Started) })
	return out, nil
}

func (s *Stores) stale(ctx context.Context, st Store, rec record) (bool, error) {
	lost, err := s.lostClaim(st.Key, rec)
	if err != nil || lost || rec.Token == "" {
		return lost, err
	}
	_, locks, err := s.hostOf(ctx, nil, st)
	if err != nil {
		return false, err
	}
	held, err := s.holdsLock(ctx, st, locks, rec)
	return !held, err
}

// lostClaim reports whether another checkout holds a claim of rec.
func (s *Stores) lostClaim(key string, rec record) (bool, error) {
	for _, claim := range rec.claims() {
		held, err := s.claimant(key, claim)
		if err != nil {
			return false, err
		}
		if held != nil && held.name() != rec.name() {
			return true, nil
		}
	}
	return false, nil
}

// refuseCheckouts is CHECKED_OUT, naming the oldest, when the store has any
// checkout. The caller holds the lock of the store's repository.
func (s *Stores) refuseCheckouts(ctx context.Context, st Store) error {
	recs, err := s.records(st.Key)
	if err != nil || len(recs) == 0 {
		return err
	}
	refused := s.errCheckedOut(fmt.Sprintf("store %s has a checkout on this machine", st.AddressName), *s.live(st, recs[0]))
	if recs[0].Kind == kindConfig {
		return refused
	}
	if kind, err := s.kindHeld(ctx, st); err == nil && s.foreign(kind) {
		refused = refused.WithFix("if this session holds the checkout, end it in " + s.settings.Vocabulary.toolFor(kind.Name) +
			"; otherwise another session may be editing it, so report the path and age to the user")
	}
	return refused
}

// LockEnd is what became of a checkout's lock when the checkout ended.
type LockEnd string

// The ends of a lock.
const (
	// LockNone: the checkout recorded no lock.
	LockNone LockEnd = "none"
	// LockReleased: the lock was the checkout's, and is free.
	LockReleased LockEnd = "released"
	// LockSkipped: the lock was already released, or taken by another
	// checkout, so it was left alone.
	LockSkipped LockEnd = "skipped"
)

// Discarded is a checkout that Discard ended.
type Discarded struct {
	CheckoutInfo
	Lock LockEnd
	// DroppedStaged reports that staged metadata went with the checkout, even
	// some staged while it was being discarded. It is false when another command
	// ended the checkout first.
	DroppedStaged bool
	// StagedFields names the staged metadata fields that went with the
	// checkout, sorted. It is empty beside a true DroppedStaged when an older
	// version of this module staged them.
	StagedFields []string
	Cost         githost.Cost
}

// Discard ends the checkout that p, any path in its directory, names, and
// deletes its copy without committing anything. It releases the lock first, and
// keeps everything when the release cannot be confirmed, so that it can be run
// again. It works under every policy.
func (s *Stores) Discard(ctx context.Context, p string) (Discarded, error) {
	co, err := s.openFor(ctx, nil, p, useEnd)
	if err != nil {
		return Discarded{}, err
	}
	out := Discarded{CheckoutInfo: co.info()}
	if out.Lock, out.Cost, err = s.releaseLock(ctx, nil, co); err != nil {
		return Discarded{}, s.kept(co, false, err)
	}
	dropped, err := s.end(ctx, co)
	if err != nil {
		return Discarded{}, s.kept(co, true, err)
	}
	out.DroppedStaged, out.StagedFields = dropped.StagedRow != "", dropped.StagedFields
	return out, nil
}

func (s *Stores) releaseLock(ctx context.Context, rd *reading, co *checkout) (LockEnd, githost.Cost, error) {
	if co.rec.Token == "" {
		return LockNone, githost.Cost{}, nil
	}
	_, locks, err := s.hostOf(ctx, rd, co.st)
	if co.st.hosted() && hasCode(err, CodeStoreUnreadable) {
		// A clone can wait for this discard to be replaced, and only one driver exists.
		_, locks, err = s.hostFor(ctx, rd, co.st, "")
	}
	if err != nil {
		return "", githost.Cost{}, err
	}
	hold, err := locks.Resume(co.rec.ID, co.rec.Token, co.label())
	if err != nil {
		return "", githost.Cost{}, err
	}
	// A release alone cannot tell a lock that was already gone from one it ended.
	var res gitlock.Result
	if err = hold.Verify(ctx); err == nil {
		res, err = hold.Release(ctx)
	}
	switch {
	case hasCode(err, gitlock.CodeFenced):
		return LockSkipped, res.Cost, nil
	case err != nil:
		return "", res.Cost, hostFailure(co.st, err)
	case res.Outcome != gitlock.Applied:
		return "", res.Cost, fault.CodeUpstreamError.New(
			fmt.Sprintf("whether the lock on %s was released cannot be told: %v", co.label(), res.Cause), "run the command again").WithCause(res.Cause)
	}
	return LockReleased, res.Cost, nil
}

// kept details, on the error of a checkin or discard that failed once its
// checkout was open, what the operation left in place. Before the lock is
// settled the checkout is whole: its copy, its staged row, and its lock when it
// has them. After the lock is settled, by a release or by the commit that
// carried it, no lock is left, and the checkout is left only as far as its
// record still is, since ending it removes the record last.
//
// A usage error is left as it is, since its fix is in the checkout's own files,
// which it plainly keeps, and so is the error of a checkout that another command
// ended meanwhile, which left nothing.
func (s *Stores) kept(co *checkout, settled bool, err error) error {
	if err == nil || fault.Payload(err).Exit() == fault.ExitUsage || errors.Is(err, errCheckoutEnded) {
		return err
	}
	rec := co.rec
	if settled {
		// Read without the repository's lock: it reports what is left, and decides
		// nothing.
		var readErr error
		if rec, readErr = s.readRecord(co.st.Key, co.rec.name()); errors.Is(readErr, fs.ErrNotExist) {
			return err
		} else if readErr != nil {
			rec = record{}
		}
		rec.Token = ""
	}
	parts := []string{"checkout"}
	if rec.StagedRow != "" {
		parts = append(parts, "staged row")
	}
	if rec.Token != "" && !hasCode(err, gitlock.CodeFenced) {
		parts = append(parts, "lock")
	}
	// Only a coded error has details.
	return amend(coded(err, "correct what the message names, then run the command again"), [2]string{"kept", strings.Join(parts, ", ")})
}
