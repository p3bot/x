package docstore

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/p3bot/x/clikit/duration"
	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/clikit/filelock"
	"github.com/p3bot/x/clikit/namematch"
	"github.com/p3bot/x/doc/docaddress"
	"github.com/p3bot/x/doc/docformat"
	"github.com/p3bot/x/doc/docindex"
)

// Input is an argument that names a document, as a user or an agent typed it.
type Input struct {
	Text string
	// Remote is the remote URL of the repository the command ran in, as git
	// prints it, or "". It only orders the candidates of an ambiguous Text.
	Remote string
}

// Accept is what an Input may be.
type Accept int

// The kinds of input an operation accepts.
const (
	// AcceptFind is a document to read or check out: an address, a full id, an
	// alias, or a fragment of a path.
	AcceptFind Accept = iota + 1
	// AcceptExact is a document to change: an address, a full id, or an alias.
	// Anything else is NOT_FOUND, never a similar document.
	AcceptExact
	// AcceptNew is an exact address for a document that need not exist.
	AcceptNew
)

// Document is a document at the head of its store.
type Document struct {
	Store Store
	// Address is the canonical address. It is zero for a file added outside
	// docstore whose path cannot be written as one.
	Address docaddress.Address
	// ID is empty for an unregistered document.
	ID    string
	Name  string
	Title string
	// Path is the file, relative to .docstore/.
	Path string
	// Row is the document's metadata as committed, never checked against the
	// schema. It is nil when there is none or it does not decode.
	Row docformat.Row
	// RowError is why the row does not decode, or "".
	RowError string
	// Modified and Author are those of the last commit that changed the body,
	// the row, or an attachment. Modified is zero when that commit has no date
	// that RFC 3339 can write.
	Modified time.Time
	Author   string
}

// Resolution is what an Input names.
type Resolution struct {
	Store Store
	// Address is the canonical address, as Document.Address.
	Address docaddress.Address
	// Document is nil for AcceptNew.
	Document *Document
	// New reports a document that a checkout on this machine is creating. Only
	// its id names it, and nothing of it is committed, so Document holds just
	// the Store, ID, Name, and Path.
	New bool
	// ByFragment reports that the input is not the document's address, id, or
	// alias, but only part of its path, so a caller shows what it matched.
	ByFragment bool
	// Notices is a notice for each hosted store that the read served without
	// bringing it to its host's head, or found renamed or transferred.
	Notices []Notice
}

// Resolve returns the document that in names. An input that fits several is
// AMBIGUOUS with their addresses, whatever the remote, and one that fits none
// is NOT_FOUND. Either carries the Resolution's notices with fault.WithResult,
// as does any other failure of a read that has some.
func (s *Stores) Resolve(ctx context.Context, in Input, accept Accept) (Resolution, error) {
	switch accept {
	case AcceptFind, AcceptExact:
		rd := newReading()
		var res Resolution
		err := s.withDocument(ctx, rd, in, accept, func(_ *session, found Resolution) error {
			res = found
			return nil
		})
		if err != nil {
			res = Resolution{}
		}
		res.Notices = rd.notices
		return res, carry(err, res, rd.notices)
	case AcceptNew:
		return s.resolveNew(ctx, in.Text)
	}
	return Resolution{}, fmt.Errorf("docstore: unknown input kind %d", accept)
}

func (s *Stores) resolveNew(ctx context.Context, text string) (Resolution, error) {
	addr, err := s.parseAddress(text)
	if err != nil {
		return Resolution{}, err
	}
	if err := addr.CheckExact(); err != nil {
		return Resolution{}, err
	}
	reg, err := s.loadRegistry(ctx)
	if err != nil {
		return Resolution{}, err
	}
	st, err := s.findStore(reg, addr.Store())
	if err != nil {
		return Resolution{}, err
	}
	return Resolution{Store: st, Address: address(st, addr.Path())}, nil
}

// parseAddress parses text as an address at the head.
func (s *Stores) parseAddress(text string) (docaddress.Address, error) {
	if docaddress.Classify(text) == docaddress.KindFilesystem {
		return docaddress.Address{}, invalidArgument(
			fmt.Sprintf("%q is a path on this machine, not a document address", text), s.settings.Vocabulary.filesystemFix())
	}
	addr, err := docaddress.Parse(text)
	if err != nil {
		return docaddress.Address{}, err
	}
	if addr.Pinned() {
		return docaddress.Address{}, invalidArgument(
			fmt.Sprintf("%s is pinned to a revision, which is not supported here", addr),
			"drop @"+addr.Rev()+" to name the document at the head")
	}
	return addr, nil
}

// query is a parsed Input.
type query struct {
	Input
	accept Accept
	kind   docaddress.Kind
	// addr is set for KindAddress.
	addr docaddress.Address
}

func (s *Stores) parseInput(in Input, accept Accept) (query, error) {
	q := query{Input: in, accept: accept, kind: docaddress.Classify(in.Text)}
	switch q.kind {
	case docaddress.KindFilesystem, docaddress.KindAddress:
		addr, err := s.parseAddress(in.Text)
		if err != nil {
			return query{}, err
		}
		if addr.Path() == "" {
			return query{}, addr.CheckExact()
		}
		q.addr = addr
	case docaddress.KindID, docaddress.KindPath:
		if in.Text == "" {
			return query{}, invalidArgument("the document is empty", "name a document, such as store:path")
		}
	}
	return q, nil
}

// withDocument resolves in and runs use with the one document it names, at the
// commit the session then reads the document's store at. use runs under that
// store's lock, so the store's index stays at that commit and the store cannot
// be forgotten. rd is as for withIndex.
func (s *Stores) withDocument(ctx context.Context, rd *reading, in Input, accept Accept, use func(*session, Resolution) error) error {
	return s.withDocumentFiles(ctx, rd, in, accept, nil, use)
}

// readSet returns the files whose content a read of one document needs, from the
// tree that the session reads the document's store at, and those it can do
// without when the host cannot give them.
type readSet func(*session, Resolution) (need, want []treeFile, err error)

// withDocumentFiles is withDocument for a use that also reads the files of needs,
// which may be nil for none. A clone that lacks some fetches them with the lock
// released, and the document is then resolved again at the head as it is by then.
// A wanted file that cannot be fetched is spared by the read, which use tells
// from ses.rd.spared.
func (s *Stores) withDocumentFiles(ctx context.Context, rd *reading, in Input, accept Accept, needs readSet, use func(*session, Resolution) error) error {
	q, err := s.parseInput(in, accept)
	if err != nil {
		return err
	}
	cover := s.pick()
	if q.kind == docaddress.KindAddress {
		cover = s.pick(q.addr.Store())
	}
	return s.withIndex(ctx, rd, cover, func(ses *session) error {
		var lacked lack
		return s.fetching(ctx, ses.rd, func() (_ lack, err error) {
			// settle follows the index, which only an update moves to the clone's head.
			if !lacked.none() {
				if err := ses.refresh(ctx, lacked.st); err != nil {
					return lack{}, err
				}
			}
			res, lock, err := ses.settle(ctx, func() (Resolution, error) { return ses.resolve(ctx, q) })
			if err != nil {
				return lack{}, err
			}
			defer func() { err = join(err, lock.Release()) }()
			if needs != nil {
				if lacked, err = ses.lackingFor(ctx, res, needs); err != nil {
					return lack{}, err
				}
			}
			if lacked.none() {
				return lack{}, use(ses, res)
			}
			// What is spared is not fetched, so the head has not moved for it.
			lacked.spare = func(cause error) {
				ses.rd.spare(res.Store.Key, lacked.wanted)
				ses.rd.fail(res.Store.Key, cause)
				lacked = lack{}
			}
			return lacked, nil
		})
	})
}

// lackingFor returns what of needs the clone of res's store lacks, but for the
// wanted files the read spared, with no spare yet. The caller holds the store's
// lock.
func (ses *session) lackingFor(ctx context.Context, res Resolution, needs readSet) (lack, error) {
	st, spared := res.Store, ses.rd.spared[res.Store.Key]
	var need, want []treeFile
	l, err := ses.stores.lacking(ctx, st, func() ([]treeFile, error) {
		var err error
		if need, want, err = needs(ses, res); err != nil {
			return nil, err
		}
		want = slices.DeleteFunc(want, func(f treeFile) bool { return spared[f.blob] })
		return slices.Concat(need, want), nil
	})
	if err != nil || l.none() {
		return l, err
	}
	needed := map[string]bool{}
	for _, f := range need {
		needed[f.blob] = true
	}
	var files, wanted []treeFile
	for _, f := range l.files {
		if needed[f.blob] {
			files = append(files, f)
		} else {
			wanted = append(wanted, f)
		}
	}
	return lack{st: st, files: files, wanted: wanted}, nil
}

// settle runs resolve until the index holds still, so that ses.heads is the
// commit at which the document found is at its path. It returns the lock of the
// document's store, which keeps it so. resolve reads the index more than once,
// so a NOT_FOUND or AMBIGUOUS of an index that moved is no answer either.
func (ses *session) settle(ctx context.Context, resolve func() (Resolution, error)) (Resolution, *filelock.Lock, error) {
	for {
		res, err := resolve()
		if _, answered := errors.AsType[*fault.Error](err); answered {
			moved, movedErr := ses.anyMoved(ctx)
			if movedErr != nil {
				return Resolution{}, nil, movedErr
			}
			if moved {
				continue
			}
		}
		if err != nil {
			return Resolution{}, nil, err
		}
		lock, err := ses.stores.lockStore(ctx, res.Store.Key)
		if err != nil {
			return Resolution{}, nil, err
		}
		moved, err := ses.moved(ctx, res.Store.Key)
		if err == nil && !moved {
			return res, lock, nil
		}
		if err = join(err, lock.Release()); err != nil {
			return Resolution{}, nil, err
		}
	}
}

func (ses *session) resolve(ctx context.Context, q query) (Resolution, error) {
	found, err := ses.exact(ctx, q)
	if err != nil {
		return Resolution{}, err
	}
	if len(found) == 0 && q.kind == docaddress.KindID {
		doc, err := ses.stores.newDocument(ses.covered, q.Text)
		if err != nil {
			return Resolution{}, err
		}
		if doc != nil {
			return Resolution{Store: doc.Store, Document: doc, New: true}, nil
		}
	}
	byFragment := false
	if len(found) == 0 && q.accept == AcceptFind {
		if found, err = ses.fragment(ctx, q); err != nil {
			return Resolution{}, err
		}
		byFragment = true
	}
	switch len(found) {
	case 0:
		message := fmt.Sprintf("no document matches %q", q.Text)
		if q.accept == AcceptExact {
			message = fmt.Sprintf("no document has the address, id, or alias %q", q.Text)
		}
		return Resolution{}, fault.CodeNotFound.New(message, ses.orSync(ses.stores.settings.Vocabulary.findFix(), ses.covered...))
	case 1:
		d := found[0]
		return Resolution{Store: d.Store, Address: d.Address, Document: &d, ByFragment: byFragment}, nil
	}
	return Resolution{}, ambiguous(q.Text, q.Remote, found)
}

// orSync adds to the fix of a lookup that found nothing in stores a sync of each
// that the read served from its clone without asking the host. A store that
// failed to reach its host's head is left to its notice, which has the cause.
func (ses *session) orSync(fix string, stores ...Store) string {
	var syncs []string
	for _, st := range stores {
		last, unasked := ses.rd.unasked[st.Key]
		if _, failed := ses.rd.causes[st.Key]; !unasked || failed {
			continue
		}
		// A sync just now is 1s ago, since an age of zero reads as no time at all.
		age := max(ses.stores.now().Sub(last), time.Second)
		syncs = append(syncs, fmt.Sprintf("store %s last synced %s ago, %s",
			st.AddressName, duration.Format(age), ses.stores.settings.Vocabulary.syncFix(st)))
	}
	if len(syncs) == 0 {
		return fix
	}
	return fix + "; if another machine may have added or changed it since the last sync, sync the store and run the command again: " +
		strings.Join(syncs, "; ")
}

// exact returns the documents with q's address, or its id, or its alias.
func (ses *session) exact(ctx context.Context, q query) ([]Document, error) {
	if q.kind == docaddress.KindAddress {
		return ses.documents(ses.index.ByAddress(ctx, ses.keys(), q.addr.Path()))
	}
	if q.kind == docaddress.KindID {
		found, err := ses.documents(ses.index.ByID(ctx, ses.keys(), q.Text))
		if err != nil || len(found) > 0 {
			return found, err
		}
	}
	return ses.documents(ses.index.ByAlias(ctx, ses.keys(), q.Text))
}

// fragment returns the documents whose path best matches q. A path that no
// address can be written for is not a match, since nothing could then name it.
func (ses *session) fragment(ctx context.Context, q query) ([]Document, error) {
	text := q.Text
	if q.kind == docaddress.KindAddress {
		text = q.addr.Path()
	}
	candidates, err := ses.index.Candidates(ctx, ses.keys())
	if err != nil {
		return nil, err
	}
	candidates = slices.DeleteFunc(candidates, func(c docindex.Candidate) bool {
		return address(ses.reg.byKey(c.Store.Key), c.Address) == docaddress.Address{}
	})
	best := namematch.Match(text, candidates, func(c docindex.Candidate) []string {
		return []string{c.Address, c.Name}
	}).Best()
	// Only a single match is read from the index; more are only listed.
	if len(best) == 1 {
		return ses.documents(ses.index.ByAddress(ctx, []string{best[0].Store.Key}, best[0].Address))
	}
	found := make([]Document, len(best))
	for i, c := range best {
		st := ses.reg.byKey(c.Store.Key)
		found[i] = Document{Store: st, Address: address(st, c.Address), ID: c.ID, Name: c.Name}
	}
	return found, nil
}

// documents converts the result of an index lookup.
func (ses *session) documents(found []docindex.Document, err error) ([]Document, error) {
	if err != nil {
		return nil, err
	}
	out := make([]Document, len(found))
	for i, d := range found {
		out[i] = ses.document(d)
	}
	return out, nil
}

func (ses *session) document(d docindex.Document) Document {
	st := ses.reg.byKey(d.Store.Key)
	return Document{
		Store: st, Address: address(st, d.Address), ID: d.ID, Name: d.Name, Title: d.Title,
		Path: d.Path, Row: d.Row, RowError: d.RowError, Modified: d.Modified, Author: d.Author,
	}
}

// address returns the canonical address of a path in a store, or the zero
// Address for a path that has none.
func address(st Store, path string) docaddress.Address {
	a, err := docaddress.New(st.AddressName, "", path)
	if err != nil {
		return docaddress.Address{}
	}
	return a
}

// ambiguous lists the documents that input matches, those of stores whose
// repository has remote's owner first.
func ambiguous(input, remote string, found []Document) error {
	host, owner := remoteOwner(remote)
	near := func(d Document) int {
		r := d.Store.Repo
		if owner != "" && strings.EqualFold(r.Host, host) && strings.EqualFold(r.Owner, owner) {
			return 0
		}
		return 1
	}
	addresses := map[docaddress.Address]int{}
	for _, d := range found {
		addresses[d.Address]++
	}
	// Files added outside docstore can share an address or have none. Only the
	// id then names one.
	label := func(d Document) string {
		if (addresses[d.Address] > 1 || d.Address == docaddress.Address{}) && d.ID != "" {
			return d.ID
		}
		return d.Address.String()
	}
	found = slices.Clone(found)
	slices.SortStableFunc(found, func(a, b Document) int {
		return cmp.Or(cmp.Compare(near(a), near(b)), strings.Compare(a.Store.AddressName, b.Store.AddressName),
			strings.Compare(a.Address.Path(), b.Address.Path()), strings.Compare(a.ID, b.ID))
	})
	labels := make([]string, len(found))
	for i, d := range found {
		labels[i] = label(d)
	}
	return fault.Ambiguous("document", input, labels,
		"repeat the command with one of the accepted values",
		"narrow the input with more of the path, or with the store as store:path")
}

// remoteOwner returns the host and the owner of a remote URL as git prints it,
// HTTPS, SSH, or the short SSH form user@host:owner/repo. Both are empty for a
// URL that names no owner, such as a local path.
func remoteOwner(remote string) (host, owner string) {
	var path string
	if strings.Contains(remote, "://") {
		u, err := url.Parse(remote)
		if err != nil {
			return "", ""
		}
		host, path = u.Hostname(), u.Path
	} else {
		before, after, ok := strings.Cut(remote, ":")
		if !ok || strings.Contains(before, "/") {
			return "", ""
		}
		_, host, ok = strings.Cut(before, "@")
		if !ok {
			host = before
		}
		path = after
	}
	owner, _, ok := strings.CutLast(strings.Trim(path, "/"), "/")
	if !ok || host == "" {
		return "", ""
	}
	return host, owner
}

// ResolveIDPrefix returns the one document directly in a directory whose id
// starts with prefix, of at least docindex.MinPrefixLength characters. dir is
// an address, store:dir, or store: for the top of the store.
func (s *Stores) ResolveIDPrefix(ctx context.Context, dir, prefix string) (Resolution, error) {
	addr, err := s.parseAddress(dir)
	if err != nil {
		return Resolution{}, err
	}
	rd := newReading()
	var res Resolution
	err = s.withIndex(ctx, rd, s.pick(addr.Store()), func(ses *session) error {
		found, err := ses.documents(ses.index.ByIDPrefix(ctx, ses.keys(), addr.Path(), prefix))
		switch {
		case errors.Is(err, docindex.ErrPrefixTooShort):
			return invalidArgument(fmt.Sprintf("the id prefix %q is too short", prefix),
				fmt.Sprintf("give at least %d characters of the id", docindex.MinPrefixLength)).WithCause(err)
		case err != nil:
			return err
		case len(found) == 0:
			return fault.CodeNotFound.New(fmt.Sprintf("no document in %s has an id starting with %q", addr, prefix),
				ses.orSync(s.settings.Vocabulary.findFix(), ses.covered...))
		case len(found) > 1:
			return ambiguous(prefix, "", found)
		}
		res = Resolution{Store: found[0].Store, Address: found[0].Address, Document: &found[0]}
		return nil
	})
	if err != nil {
		res = Resolution{}
	}
	res.Notices = rd.notices
	return res, carry(err, res, rd.notices)
}
