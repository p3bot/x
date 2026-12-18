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

// ListLocks returns every lock of a store, oldest first. Locks are always read
// from the host.
func (s *Stores) ListLocks(ctx context.Context, store string) ([]Lock, error) {
	reg, err := s.loadRegistry(ctx)
	if err != nil {
		return nil, err
	}
	st, err := s.findStore(reg, store)
	if err != nil {
		return nil, err
	}
	_, locks, err := s.hostOf(st)
	if err != nil {
		return nil, err
	}
	held, err := locks.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("list the locks of store %s: %w", st.AddressName, err)
	}
	var out []Lock
	err = s.withIndex(ctx, nil, s.pick(store), func(ses *session) error {
		out = nil
		for _, info := range held {
			lock := Lock{Store: st, Info: info}
			docs, err := ses.documents(ses.index.ByID(ctx, ses.keys(), info.ID))
			if err != nil {
				return err
			}
			if len(docs) > 0 {
				lock.Address = docs[0].Address
			}
			out = append(out, lock)
		}
		return nil
	})
	slices.SortStableFunc(out, func(a, b Lock) int { return cmp.Or(a.Start.Compare(b.Start), strings.Compare(a.ID, b.ID)) })
	return out, err
}

// LockState is whether a document is locked.
type LockState struct {
	Store   Store
	Address docaddress.Address
	// ByFragment is as in Resolution.
	ByFragment bool
	// Lock is nil when the document is not locked.
	Lock *Lock
}

// GetLock reads the lock of the document that in names. A full id that names no
// document, but a lock in a registered local store, is that lock.
func (s *Stores) GetLock(ctx context.Context, in Input) (LockState, error) {
	found, err := s.findLock(ctx, in, AcceptFind)
	return found.LockState, err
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
		return ReleasedLock{}, err
	}
	out := ReleasedLock{LockState: found.LockState}
	if found.settings.ReadOnly {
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

func (s *Stores) findLock(ctx context.Context, in Input, accept Accept) (foundLock, error) {
	var out foundLock
	id := ""
	err := s.withDocument(ctx, nil, in, accept, func(ses *session, res Resolution) error {
		out = foundLock{
			LockState: LockState{Store: res.Store, Address: res.Address, ByFragment: res.ByFragment},
			settings:  s.settings.store(ses.reg, res.Store),
		}
		id = res.Document.ID
		if id == "" {
			// The lock of a document with no id yet is on the one its checkout minted.
			rec, err := s.claimant(res.Store.Key, claimOf(*res.Document))
			if err == nil && rec != nil {
				id = rec.ID
			}
			return err
		}
		return nil
	})
	if hasCode(err, fault.CodeNotFound) && docaddress.IsID(in.Text) {
		return s.lockByID(ctx, in.Text, err)
	}
	if err != nil || id == "" {
		return out, err
	}
	return out, s.readLock(ctx, &out, id)
}

// lockByID finds a lock whose id names no document. missing is the error when no
// store has one. An unwritable store is not asked: this version takes no lock there,
// and cannot read one.
func (s *Stores) lockByID(ctx context.Context, id string, missing error) (foundLock, error) {
	reg, err := s.loadRegistry(ctx)
	if err != nil {
		return foundLock{}, err
	}
	var unread error
	for _, st := range reg.stores {
		if st.unwritable() {
			continue
		}
		out := foundLock{LockState: LockState{Store: st}, settings: s.settings.store(reg, st)}
		if err := s.readLock(ctx, &out, id); err != nil {
			unread = join(unread, fmt.Errorf("store %s: %w", st.AddressName, err))
		} else if out.Lock != nil {
			return out, nil
		}
	}
	// A lock that could not be read may be the one named.
	return foundLock{}, cmp.Or(unread, missing)
}

func (s *Stores) readLock(ctx context.Context, out *foundLock, id string) error {
	var err error
	if _, out.locks, err = s.hostOf(out.Store); err != nil {
		return err
	}
	info, held, err := out.locks.Read(ctx, id)
	if err != nil {
		return fmt.Errorf("read the lock of %s: %w", id, err)
	}
	if held {
		out.Lock = &Lock{Store: out.Store, Address: out.Address, Info: info}
	}
	return nil
}
