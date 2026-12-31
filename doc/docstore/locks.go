package docstore

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/doc/docaddress"
	"github.com/p3bot/x/git/githost"
	"github.com/p3bot/x/git/gitlock"
)

// Lock is a document's lock, as its store's host holds it.
type Lock struct {
	Store Store
	// Address is the document's address, or zero when the lock's id names no
	// committed document, such as one still being created.
	Address docaddress.Address
	// Info holds the lock's id, kind, holder, and times.
	gitlock.Info
}

// LockList is the locks of a store.
type LockList struct {
	Locks []Lock
	// Notices is as in Resolution, for the documents the locks were matched to.
	Notices []Notice
}

// ListLocks returns every lock of a store of the tool's own kind, and of no other
// store in its repository, oldest first. Locks are always read
// from the host, and a lock whose host cannot be reached is an error. Each is
// matched to its document through the index, as a read finds it. An error after
// the locks were read carries the LockList with fault.WithResult when it has
// notices.
func (s *Stores) ListLocks(ctx context.Context, store string) (LockList, error) {
	reg, err := s.loadRegistry(ctx)
	if err != nil {
		return LockList{}, err
	}
	st, err := s.findStore(reg, store)
	if err != nil {
		return LockList{}, err
	}
	rd := newReading()
	fail := func(err error) (LockList, error) {
		out := LockList{Notices: rd.notices}
		return out, carry(err, out, out.Notices)
	}
	if _, err := s.ownStore(ctx, rd, st); err != nil {
		return fail(err)
	}
	_, locks, err := s.hostOf(ctx, nil, st)
	if err != nil {
		return fail(err)
	}
	held, err := locks.List(ctx)
	if err != nil {
		return fail(fmt.Errorf("list the locks of store %s: %w", st.AddressName, hostFailure(st, err)))
	}
	var out LockList
	err = s.withIndex(ctx, rd, coverage{pick: s.pick(store), rule: kindNamed}, func(ses *session) error {
		out.Locks = nil
		for _, info := range held {
			lock := Lock{Store: st, Info: info}
			docs, err := ses.documents(ses.index.ByID(ctx, ses.keys(), info.ID))
			if err != nil {
				return err
			}
			if len(docs) > 0 {
				lock.Address = docs[0].Address
			}
			out.Locks = append(out.Locks, lock)
		}
		return nil
	})
	slices.SortStableFunc(out.Locks, func(a, b Lock) int { return cmp.Or(a.Start.Compare(b.Start), strings.Compare(a.ID, b.ID)) })
	out.Notices = rd.notices
	return out, carry(err, out, out.Notices)
}

// LockState is whether a document is locked.
type LockState struct {
	Store   Store
	Address docaddress.Address
	// ID is the document's id, or the one that its checkout on this machine
	// reserved for it, or that of a lock that names no document. It is empty only
	// for a document that has neither, such as a file added outside docstore.
	ID string
	// ByFragment is as in Resolution.
	ByFragment bool
	// Lock is nil when the document is not locked.
	Lock *Lock
	// Notices is as in Resolution, for the stores searched for the document.
	Notices []Notice
}

// GetLock reads the lock of the document that in names, from its store's host.
// A full id that names no document, but a lock in a registered store, is that
// lock, or WRONG_KIND when the store is of another kind. An error carries the LockState with fault.WithResult when it has
// notices.
func (s *Stores) GetLock(ctx context.Context, in Input) (LockState, error) {
	found, err := s.findLock(ctx, in, AcceptFind)
	return found.LockState, carry(err, found.LockState, found.Notices)
}

// ReleasedLock is the result of ForceRelease. Its Lock is the one released, with
// its holder, or nil when the document was not locked.
type ReleasedLock struct {
	LockState
	Cost githost.Cost
}

// ForceRelease ends the lock of the document that in names, by its exact address,
// id, or alias, or of a full id that names only a lock. Whoever held it cannot
// check in any more, so only a user should decide on it. It works under every lock
// policy. A lock that changes hands meanwhile is kept, and the error is LOCKED
// with its new holder.
func (s *Stores) ForceRelease(ctx context.Context, in Input) (ReleasedLock, error) {
	found, err := s.findLock(ctx, in, AcceptExact)
	if err != nil {
		return ReleasedLock{}, carry(err, ReleasedLock{LockState: found.LockState}, found.Notices)
	}
	out := ReleasedLock{LockState: found.LockState}
	if found.settings.readOnly() {
		return ReleasedLock{}, s.errReadOnlyMachine(found.Store)
	}
	if found.Lock == nil {
		return out, nil
	}
	label := found.Lock.ID
	if found.Address != (docaddress.Address{}) {
		label = found.Address.String()
	}
	res, err := found.locks.ForceRelease(ctx, found.Lock.ID, found.Lock.Token, label)
	err = hostFailure(found.Store, err)
	out.Cost = res.Cost
	if err == nil && res.Outcome != gitlock.Applied {
		cause := causeOf(res.Cause)
		err = fault.CodeUpstreamError.New(fmt.Sprintf("whether the lock on %s was released cannot be told: %v", label, cause),
			"run the command again").WithCause(cause)
	}
	if err != nil {
		out.Lock = nil
		return withResult(out, err)
	}
	if res.Released == nil {
		out.Lock = nil
	}
	return out, nil
}

// foundLock is a lock's state, with what a release of it needs.
type foundLock struct {
	LockState
	settings StoreSettings
	locks    *gitlock.Locks
}

// findLock finds the lock that in names. Its LockState holds the notices of the
// search, also beside an error.
func (s *Stores) findLock(ctx context.Context, in Input, accept Accept) (out foundLock, err error) {
	rd := newReading()
	defer func() { out.Notices = rd.notices }()
	err = s.withDocument(ctx, rd, in, accept, func(ses *session, res Resolution) error {
		out = foundLock{
			LockState: LockState{Store: res.Store, Address: res.Address, ID: res.Document.ID, ByFragment: res.ByFragment},
			settings:  ses.reg.settings(res.Store.Key),
		}
		if out.ID == "" {
			// The lock of a document with no id yet is on the one its checkout minted.
			rec, err := s.claimant(res.Store.Key, claimOf(*res.Document))
			if err == nil && rec != nil {
				out.ID = rec.ID
			}
			return err
		}
		return nil
	})
	// The lock of a store that is gone from its directory can still be released.
	if (hasCode(err, fault.CodeNotFound) || notHeld(err)) && docaddress.IsID(in.Text) {
		return s.lockByID(ctx, rd, in.Text, err)
	}
	if err != nil || out.ID == "" {
		return out, err
	}
	// A host that the search could not reach is not waited for again.
	if err := rd.unavailable(out.Store); err != nil {
		return out, err
	}
	return out, s.readLock(ctx, rd, &out)
}

// lockByID finds a lock whose id names no document, such as one whose document
// was deleted, by asking the host of every store. missing is the error when no
// store has one. A host that rd found unreachable is not asked.
func (s *Stores) lockByID(ctx context.Context, rd *reading, id string, missing error) (foundLock, error) {
	reg, err := s.loadRegistry(ctx)
	if err != nil {
		return foundLock{}, err
	}
	var unread error
	for _, st := range reg.stores {
		out := foundLock{LockState: LockState{Store: st, ID: id}, settings: reg.settings(st.Key)}
		err := rd.unavailable(st)
		if err == nil {
			err = s.readLock(ctx, rd, &out)
		}
		if err != nil {
			unread = join(unread, fmt.Errorf("store %s: %w", st.AddressName, err))
		} else if out.Lock != nil {
			kind, err := s.ownStore(ctx, rd, st)
			switch {
			case hasCode(err, CodeWrongKind):
				err = s.errWrongKind(OtherKind{Store: st, Kind: kind.Name, ID: id})
			case notHeld(err):
				err = nil
			}
			if err != nil {
				return foundLock{}, err
			}
			return out, nil
		}
	}
	// A lock that could not be read may be the one named.
	return foundLock{}, cmp.Or(unread, missing)
}

// readLock reads into out the lock of its ID.
func (s *Stores) readLock(ctx context.Context, rd *reading, out *foundLock) error {
	var err error
	if _, out.locks, err = s.hostOf(ctx, rd, out.Store); err != nil {
		return err
	}
	info, held, err := out.locks.Read(ctx, out.ID)
	if err != nil {
		return fmt.Errorf("read the lock of %s: %w", out.ID, hostFailure(out.Store, err))
	}
	if held {
		out.Lock = &Lock{Store: out.Store, Address: out.Address, Info: info}
	}
	return nil
}
