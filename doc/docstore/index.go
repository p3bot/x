package docstore

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"time"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/clikit/filelock"
	"github.com/p3bot/x/doc/docformat"
	"github.com/p3bot/x/doc/docindex"
)

// session is one operation's use of the index.
type session struct {
	stores *Stores
	rd     *reading
	reg    registry
	// covered is the stores the operation reads, and nothing else is updated.
	covered []Store
	index   *docindex.Index
	// apart is the stores that the operation can do without, and why each was left
	// out.
	apart []unreadStore
	// partial is set when the answer may lack documents of the stores set apart, so
	// that each has a notice.
	partial bool
	// heads is the commit each covered store is read at, by key, and kinds its kind
	// there.
	heads map[string]point
	kinds map[string]docformat.StoreKind
	// recovered is set once the index was reset, which an operation does once.
	recovered bool
}

// coverage is the stores that an operation reads.
type coverage struct {
	pick func(registry) ([]Store, error)
	rule kindRule
	// apart sets a store that has a fault of its own apart in the session, and goes
	// on without it. The operation then answers for that store.
	apart bool
}

// kindRule is what an operation makes of the kinds of the stores it covers. A
// store whose kind cannot be read is served under no rule, since its files cannot
// be told apart.
type kindRule int

const (
	// kindAny covers every store.
	kindAny kindRule = iota
	// kindRead covers every store but one that defines the tool's own kind
	// otherwise, which is refused.
	kindRead
	// kindOwn is kindRead that leaves out the stores of other kinds.
	kindOwn
	// kindNamed is kindRead that refuses the stores of other kinds, as each was
	// named.
	kindNamed
)

// withIndex runs read over an index that serves the stores that cover picks: each
// hosted one synced first when it is due, and each at its clone's head, or at
// the commit its index was built at when the head's content cannot be fetched.
// rd gathers what each lookup of one operation learns, so that a host found
// unreachable is asked nothing more; nil is a reading of its own. A damaged
// index is replaced and read runs again, so read starts from nothing each time.
func (s *Stores) withIndex(ctx context.Context, rd *reading, cover coverage, read func(*session) error) (err error) {
	ses, err := s.openSession(ctx, rd, cover.pick)
	if err != nil {
		return err
	}
	defer func() { err = join(err, ses.close()) }()
	picked := ses.covered
	err = ses.recovering(ctx, func() error {
		ses.covered, ses.apart, ses.partial = picked, nil, false
		var covered []Store
		for _, st := range picked {
			in, err := ses.admit(ctx, st, cover.rule)
			if cover.apart && ctx.Err() == nil && ownFault(err) {
				ses.apart = append(ses.apart, unreadStore{st, err})
				continue
			}
			if err != nil {
				return err
			}
			if in {
				covered = append(covered, st)
			}
		}
		ses.covered = covered
		return read(ses)
	})
	return join(err, ses.notices(ctx))
}

func (s *Stores) openSession(ctx context.Context, rd *reading, cover func(registry) ([]Store, error)) (_ *session, err error) {
	lock, err := s.lockLayout(ctx)
	if err != nil {
		return nil, err
	}
	if rd == nil {
		rd = newReading()
	}
	ses := &session{stores: s, rd: rd, heads: map[string]point{}, kinds: map[string]docformat.StoreKind{}}
	defer func() {
		if err = join(err, lock.Release()); err != nil {
			err = join(err, ses.close())
		}
	}()
	if ses.reg, err = s.readRegistry(); err != nil {
		return nil, err
	}
	if ses.covered, err = cover(ses.reg); err != nil {
		return nil, err
	}
	return ses, ses.open(ctx)
}

// ownFault reports whether err is a fault of one store, which says nothing of the
// others.
func ownFault(err error) bool {
	return notHeld(err) || hasCode(err, CodeStoreConfigInvalid) || hasCode(err, CodeKindMismatch) || hasCode(err, CodeStoreUnreadable)
}

// apartErr is why the stores set apart were left out, or nil when none was.
func (ses *session) apartErr() error {
	var err error
	for _, a := range ses.apart {
		err = join(err, a.err)
	}
	return err
}

// answerPartly lets the covered stores answer for all, or is apartErr when there
// are none.
func (ses *session) answerPartly() error {
	if len(ses.covered) == 0 {
		return ses.apartErr()
	}
	ses.partial = true
	return nil
}

// admit serves a store, and reports whether the operation covers it under rule.
func (ses *session) admit(ctx context.Context, st Store, rule kindRule) (bool, error) {
	s := ses.stores
	// A store that is left out is not worth a request to its host, nor a notice
	// that the host is down.
	if rule == kindOwn && st.hosted() && !ses.rd.tried[st.repoKey] {
		if _, due, err := s.syncDue(ctx, st, s.syncTTL(ses.reg, st)); err == nil && due && ses.leftOut(ctx, st) {
			return false, nil
		}
	}
	if err := ses.serve(ctx, st, rule); err != nil {
		if rule == kindOwn && ses.goneForeign(ctx, st, err) {
			return false, nil
		}
		return false, err
	}
	kind := ses.kinds[st.Key]
	switch {
	case rule == kindAny:
		return true, nil
	case rule == kindNamed:
		return true, s.refuseKind(st, kind)
	case rule == kindOwn && s.foreign(kind):
		return false, nil
	}
	return true, s.refuseMismatch(st, kind)
}

// goneForeign reports whether err is that of a store that its directory does not
// hold, and that was of another kind than the tool's own when it was last indexed,
// which is all that is known of its kind.
func (ses *session) goneForeign(ctx context.Context, st Store, err error) bool {
	if !notHeld(err) {
		return false
	}
	built, builtErr := ses.index.Built(ctx, st.Key)
	return builtErr == nil && built.Commit != "" && ses.stores.foreign(built.Store.Kind)
}

// leftOut reports whether kindOwn leaves out a store, as its clone declares its
// kind.
func (ses *session) leftOut(ctx context.Context, st Store) bool {
	kind, err := ses.clonedKind(ctx, st)
	return err == nil && ses.stores.foreign(kind)
}

// syncTTL is the least sync TTL of the stores that the operation covers in the
// repository of st, as one sync serves them all and none is read before it.
func (ses *session) syncTTL(ctx context.Context, st Store, rule kindRule) time.Duration {
	ttl := ses.stores.syncTTL(ses.reg, st)
	for _, peer := range ses.covered {
		if peer.Key == st.Key || peer.repoKey != st.repoKey {
			continue
		}
		if other := ses.stores.syncTTL(ses.reg, peer); other < ttl && (rule != kindOwn || !ses.leftOut(ctx, peer)) {
			ttl = other
		}
	}
	return ttl
}

// clonedKind is kindNow, which reads no content for a store whose index is at its
// clone's head.
func (ses *session) clonedKind(ctx context.Context, st Store) (kind docformat.StoreKind, err error) {
	s := ses.stores
	err = s.withStore(ctx, st, func() error {
		head, err := s.repo(st).head(ctx)
		if err != nil {
			return err
		}
		built, err := ses.index.Built(ctx, st.Key)
		if err == nil && builtAt(built) == st.at(head) {
			kind = built.Store.Kind
			return nil
		}
		kind, err = s.kindAt(ctx, st, st.at(head))
		return err
	})
	return kind, err
}

// serve brings a covered store's partition to where the read serves it, syncing
// a hosted store's repository first when it is due.
func (ses *session) serve(ctx context.Context, st Store, rule kindRule) error {
	if err := ses.rd.syncFirst(ctx, ses.stores, st, ses.syncTTL(ctx, st, rule)); err != nil {
		return err
	}
	return ses.refresh(ctx, st)
}

// refresh is update for a read, which serves a hosted store at the commit its
// index was built at when the content of the clone's head cannot be fetched. One
// never indexed has nothing to serve.
func (ses *session) refresh(ctx context.Context, st Store) error {
	err := ses.update(ctx, st)
	if _, failed := errors.AsType[*fetchError](err); !failed || ctx.Err() != nil {
		return err
	}
	built, builtErr := ses.index.Built(ctx, st.Key)
	if builtErr != nil || built.Commit == "" {
		return join(err, builtErr)
	}
	ses.heads[st.Key], ses.kinds[st.Key] = builtAt(built), built.Store.Kind
	ses.rd.fail(st.Key, err)
	ses.rd.mark(st, err)
	return nil
}

// notices adds to the read's notices those of the covered stores, at the commit
// each was read at, and those of the stores that a partial answer left out, which
// holds documents of the tool's own kind alone.
func (ses *session) notices(ctx context.Context) error {
	var err error
	for _, st := range ses.covered {
		err = join(err, ses.rd.notice(ctx, ses.stores, st, ses.heads[st.Key].commit))
	}
	if ses.partial {
		for _, a := range ses.apart {
			if !ses.goneForeign(ctx, a.st, a.err) {
				ses.rd.leftOut(a.st, a.err)
			}
		}
	}
	return err
}

// open opens the index, replacing a file that cannot be opened for damage. The
// caller holds the Layout lock.
func (ses *session) open(ctx context.Context) error {
	path := ses.stores.layout.indexFile()
	index, err := docindex.Open(ctx, path)
	if errors.Is(err, docindex.ErrCorrupt) && !ses.recovered {
		if index, err = resetIndex(ctx, path); err == nil {
			ses.recovered = true
		}
	}
	if errors.Is(err, docindex.ErrNewerSchema) {
		return errUpgradeIndex(err)
	}
	ses.index = index
	return ses.stores.indexErr(ctx, err)
}

// indexErr is stateErr for a failure to open, reset, or write the index, except
// one that says what is wrong with the index itself, or that has a code, such as
// that of a repository that an update reads. SQLite opens an index that it
// cannot write, so only the first write to it can fail.
func (s *Stores) indexErr(ctx context.Context, err error) error {
	if _, coded := errors.AsType[codedError](err); coded || err == nil || errors.Is(err, docindex.ErrFilesystem) {
		return err
	}
	files := s.layout.indexFiles()
	refused := slices.IndexFunc(files, func(file string) bool {
		_, cause := judgeStateFile(file)
		return writeRefused(cause)
	})
	return s.stateErr(ctx, files[max(refused, 0)], err)
}

// indexFiles returns the index file, then each file that SQLite now keeps
// beside it.
func (l Layout) indexFiles() []string {
	files := []string{l.indexFile()}
	for _, side := range docindex.SideFiles(l.indexFile()) {
		if _, err := os.Lstat(side); err == nil {
			files = append(files, side)
		}
	}
	return files
}

func resetIndex(ctx context.Context, path string) (*docindex.Index, error) {
	if err := docindex.Reset(ctx, path); err != nil {
		return nil, err
	}
	return docindex.Open(ctx, path)
}

func (ses *session) close() error {
	if ses.index == nil {
		return nil
	}
	index := ses.index
	ses.index = nil
	if err := index.Close(); err != nil {
		return fmt.Errorf("docstore: close index: %w", err)
	}
	return nil
}

// recovering runs op, and once more when it finds the index damaged. op holds
// no lock when it returns.
func (ses *session) recovering(ctx context.Context, op func() error) error {
	err := op()
	if !errors.Is(err, docindex.ErrCorrupt) || ses.recovered {
		return err
	}
	if err := ses.reset(ctx); err != nil {
		return err
	}
	return op()
}

// reset replaces a damaged index with an empty one. The caller holds no
// repository's lock. The version is read again, since a newer binary may have
// replaced the damaged file in the meantime.
func (ses *session) reset(ctx context.Context) (err error) {
	if err := ses.close(); err != nil {
		return err
	}
	lock, err := ses.stores.lockLayout(ctx)
	if err != nil {
		return err
	}
	defer func() { err = join(err, lock.Release()) }()
	ses.recovered = true
	ses.index, err = resetIndex(ctx, ses.stores.layout.indexFile())
	if errors.Is(err, docindex.ErrNewerSchema) {
		return errUpgradeIndex(err)
	}
	return ses.stores.indexErr(ctx, err)
}

// update brings the store's partition to the head of its repository, as one
// step under its repository's lock, and first has a hosted store's clone hold every
// document, row, and config.cue there. For a partition already at the head it
// reads no content, and does not look for what the clone has lost since.
func (ses *session) update(ctx context.Context, st Store) error {
	return ses.build(ctx, st, indexBuild{
		run:  ses.index.Update,
		from: func(ctx context.Context) (docindex.Build, error) { return ses.index.Built(ctx, st.Key) },
	})
}

// rebuild is update for a partition to build from nothing.
func (ses *session) rebuild(ctx context.Context, st Store) error {
	return ses.build(ctx, st, indexBuild{
		run:  ses.index.Rebuild,
		from: func(context.Context) (docindex.Build, error) { return docindex.Build{}, nil },
	})
}

type indexBuild struct {
	run func(ctx context.Context, store docindex.Store, head string, src docindex.Source) error
	// from returns the build that run starts from, or the zero Build. One already
	// at the head has the kind there, and run then reads no content.
	from func(ctx context.Context) (docindex.Build, error)
}

func (ses *session) build(ctx context.Context, st Store, build indexBuild) error {
	return ses.stores.fetching(ctx, ses.rd, func() (lacked lack, err error) {
		err = ses.stores.withStore(ctx, st, func() (err error) {
			if lacked, err = ses.buildHeld(ctx, st, build); err != nil {
				err = fmt.Errorf("index store %s: %w", st.AddressName, err)
			}
			return err
		})
		return lacked, err
	})
}

// buildHeld is build for a store that holds all the build reads, and otherwise
// returns what it lacks. The caller holds the lock of the store's repository.
func (ses *session) buildHeld(ctx context.Context, st Store, build indexBuild) (lack, error) {
	r := ses.stores.repo(st)
	commit, err := r.head(ctx)
	if err != nil {
		return lack{}, err
	}
	head := st.at(commit)
	from, err := build.from(ctx)
	if err != nil {
		return lack{}, err
	}
	kind := from.Store.Kind
	if builtAt(from) != head {
		// A clone that lost its config.cue fetches it with the files of the kind it
		// most likely declares, in one batch.
		lacked, err := ses.stores.lacking(ctx, st, func() ([]treeFile, error) { return r.file(ctx, head, docformat.ConfigFile) })
		if err == nil && !lacked.none() {
			likely := cmp.Or(kind, ses.stores.kind.StoreKind)
			lacked, err = ses.stores.lacking(ctx, st, func() ([]treeFile, error) { return indexedFiles(ctx, r, likely.Extension, head) })
		}
		if err != nil || !lacked.none() {
			return lacked, err
		}
		if kind, err = ses.stores.kindAt(ctx, st, head); err != nil {
			return lack{}, err
		}
		lacked, err = ses.stores.lacking(ctx, st, func() ([]treeFile, error) { return indexedFiles(ctx, r, kind.Extension, head) })
		if err != nil || !lacked.none() {
			return lacked, err
		}
	}
	partition := docindex.Store{Key: st.Key, Name: st.Name, Directory: head.dir, Kind: kind}
	if err := build.run(ctx, partition, commit, source{repo: r, dir: head.dir}); err != nil {
		return lack{}, ses.stores.indexErr(ctx, err)
	}
	ses.heads[st.Key], ses.kinds[st.Key] = head, kind
	return lack{}, ses.dropIndexedWrite(ctx, st)
}

// moved reports whether another process has brought the store's partition to
// another commit than the one this session reads at, and follows it there.
// What the session read from the index before is then out of date.
func (ses *session) moved(ctx context.Context, key string) (bool, error) {
	built, err := ses.index.Built(ctx, key)
	switch {
	case err != nil:
		return false, err
	case built.Commit == "":
		return false, errForgotten(key)
	case builtAt(built) == ses.heads[key]:
		return false, nil
	}
	ses.heads[key], ses.kinds[key] = builtAt(built), built.Store.Kind
	return true, ses.stores.refuseMismatch(ses.reg.byKey(key), built.Store.Kind)
}

// anyMoved is moved for every covered store, and follows each that did.
func (ses *session) anyMoved(ctx context.Context) (bool, error) {
	found := false
	for _, st := range ses.covered {
		moved, err := ses.moved(ctx, st.Key)
		if err != nil {
			return false, err
		}
		found = found || moved
	}
	return found, nil
}

// keys is the covered stores as docindex takes them.
func (ses *session) keys() []string {
	keys := make([]string, len(ses.covered))
	for i, st := range ses.covered {
		keys[i] = st.Key
	}
	return keys
}

// keysOf is keys for the stores whose kind is, or is not, the tool's own.
func (ses *session) keysOf(own bool) []string {
	return slices.DeleteFunc(ses.keys(), func(key string) bool { return ses.stores.foreign(ses.kinds[key]) == own })
}

// pick returns a cover of the stores the inputs name, each once, or of every
// registered store when there are none.
func (s *Stores) pick(inputs ...string) func(registry) ([]Store, error) {
	return func(reg registry) ([]Store, error) {
		if len(inputs) == 0 {
			return slices.Clone(reg.stores), nil
		}
		var picked []Store
		seen := map[string]bool{}
		for _, input := range inputs {
			st, err := s.findStore(reg, input)
			if err != nil {
				return nil, err
			}
			if !seen[st.Key] {
				seen[st.Key] = true
				picked = append(picked, st)
			}
		}
		return picked, nil
	}
}

// ReindexOutcome is how the rebuild of one store ended.
type ReindexOutcome struct {
	Store Store
	// Err is nil when the store was rebuilt. After a failure the store keeps
	// the index it had, unless the index file itself was damaged.
	Err error
}

// Reindex rebuilds the index of the stores named, by name or alias, or of every
// registered store when none is. A damaged index file is first replaced, and the
// next read of each other store then rebuilds that store too. Each store is
// rebuilt at its clone's head, and none is synced.
// Every store is tried, and each one's failure is in its outcome: the error is
// only for what stopped them all, such as the end of ctx. It then carries the
// outcomes of the stores already tried, if any, with fault.WithResult.
func (s *Stores) Reindex(ctx context.Context, stores ...string) (outcomes []ReindexOutcome, err error) {
	ses, err := s.openSession(ctx, nil, s.pick(stores...))
	if err != nil {
		return nil, err
	}
	defer func() {
		err = join(err, ses.close())
		if err != nil && len(outcomes) > 0 {
			err = fault.WithResult(err, outcomes)
		}
	}()
	// A rebuild meets only the damage in the pages it touches, so the whole file is
	// checked first. This is the operation's one recovery: damage met later is the
	// outcome of the store that met it.
	if !ses.recovered {
		if err := ses.reset(ctx); err != nil {
			return nil, err
		}
	}
	for _, st := range ses.covered {
		err := ses.rebuild(ctx, st)
		if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
			return outcomes, err
		}
		outcomes = append(outcomes, ReindexOutcome{Store: st, Err: err})
	}
	return outcomes, nil
}

// forgetPartition removes the store's partition. lock is its repository's, which a
// recovery gives up and takes again; the returned lock, when not nil, is held.
func (ses *session) forgetPartition(ctx context.Context, st Store, lock *filelock.Lock) (*filelock.Lock, error) {
	err := ses.stores.indexErr(ctx, ses.index.Forget(ctx, st.Key))
	if !errors.Is(err, docindex.ErrCorrupt) || ses.recovered {
		return lock, err
	}
	// The lock is gone even when its release fails, so that does not stop the
	// removal.
	released := ses.stores.release(lock)
	// The new index holds no partition of the store, so there is none to
	// remove. The store is already out of the registry.
	if err := ses.reset(ctx); err != nil {
		return nil, join(released, err)
	}
	lock, err = ses.stores.lock(ctx, ses.stores.layout.repoLock(st.repoKey))
	return lock, join(released, err)
}
