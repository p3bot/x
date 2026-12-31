package docstore

import (
	"context"
	"fmt"
	"io/fs"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/p3bot/x/clikit/atomicfile"
	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/clikit/xdg"
	"github.com/p3bot/x/doc/docaddress"
	"github.com/p3bot/x/doc/docindex"
)

// Content is a document's body.
type Content struct {
	Resolution
	// Body is the file exactly as committed.
	Body []byte
	// Commit is the head the body was read at.
	Commit string
	// Live is the checkout editing the document on this machine, or nil. Body
	// never holds its edits.
	Live *LiveCheckout
}

// Get returns the body of the document that in names, at the head.
func (s *Stores) Get(ctx context.Context, in Input) (Content, error) {
	rd := newReading()
	var content Content
	needs := func(ses *session, res Resolution) ([]treeFile, []treeFile, error) {
		need, err := s.repo(res.Store).file(ctx, ses.heads[res.Store.Key], res.Document.Path)
		return need, nil, err
	}
	err := s.withCommitted(ctx, rd, in, needs, func(ses *session, res Resolution, live *LiveCheckout) error {
		commit := ses.heads[res.Store.Key]
		body, err := s.repo(res.Store).blob(ctx, commit, res.Document.Path)
		if err != nil {
			return fmt.Errorf("read %s from store %s: %w", res.Document.Path, res.Store.AddressName, err)
		}
		content = Content{Resolution: res, Body: body, Commit: commit.commit, Live: live}
		return nil
	})
	if err != nil {
		content = Content{}
	}
	content.Notices = rd.notices
	return content, carry(err, content, rd.notices)
}

// withCommitted is withDocumentFiles for a read of committed content, with the
// document's live checkout. Neither needs nor use runs for a document never
// committed.
func (s *Stores) withCommitted(ctx context.Context, rd *reading, in Input, needs readSet, use func(*session, Resolution, *LiveCheckout) error) error {
	committed := func(ses *session, res Resolution) ([]treeFile, []treeFile, error) {
		if res.New {
			return nil, nil, nil
		}
		return needs(ses, res)
	}
	return s.withDocumentFiles(ctx, rd, in, AcceptFind, committed, func(ses *session, res Resolution) error {
		live, err := s.liveCheckout(*res.Document)
		if err != nil {
			return err
		}
		if res.New {
			message := fmt.Sprintf("document %s was never checked in", res.Document.ID)
			if live != nil {
				message += ", and is being created at " + live.Path
			}
			return fault.CodeNotFound.New(message, command(s.settings.Vocabulary.Checkin, "check it in", choice("<path>"))+" to commit it")
		}
		return use(ses, res, live)
	})
}

// AttachmentCopy is an attachment copied out of its store.
type AttachmentCopy struct {
	// Resolution is the document that owns it.
	Resolution
	// Path is the absolute path of the copy, under the agent root. It is
	// replaced by the next read and never read back.
	Path string
	// Commit is the head the attachment was read at.
	Commit string
	// Live is as in Content.
	Live *LiveCheckout
}

// GetAttachment copies an attachment of the document that in names, at the
// head, to where an agent can open it. name is the attachment's name with its
// extension, without the owner's id.
func (s *Stores) GetAttachment(ctx context.Context, in Input, name string) (AttachmentCopy, error) {
	rd := newReading()
	var out AttachmentCopy
	needs := func(ses *session, res Resolution) ([]treeFile, []treeFile, error) {
		att, err := ses.attachment(ctx, res, name)
		if err != nil {
			return nil, nil, err
		}
		need, err := s.repo(res.Store).file(ctx, ses.heads[res.Store.Key], att.Path)
		return need, nil, err
	}
	err := s.withCommitted(ctx, rd, in, needs, func(ses *session, res Resolution, live *LiveCheckout) error {
		att, err := ses.attachment(ctx, res, name)
		if err != nil {
			return err
		}
		commit := ses.heads[res.Store.Key]
		data, err := s.repo(res.Store).blob(ctx, commit, att.Path)
		if err != nil {
			return fmt.Errorf("read %s from store %s: %w", att.Path, res.Store.AddressName, err)
		}
		dest := filepath.Join(s.layout.readsDir(res.Store.Key), res.Document.ID, path.Base(att.Path))
		if err := s.writeCopy(dest, data, 0o600); err != nil {
			return orOtherRoot(err)
		}
		out = AttachmentCopy{Resolution: res, Path: dest, Commit: commit.commit, Live: live}
		return nil
	})
	if err != nil {
		out = AttachmentCopy{}
	}
	out.Notices = rd.notices
	return out, carry(err, out, rd.notices)
}

// attachment finds a document's attachment by name. One filed outside its
// owner's directory is still the owner's, but the one beside the owner wins.
func (ses *session) attachment(ctx context.Context, res Resolution, name string) (docindex.Attachment, error) {
	doc := res.Document
	var all []docindex.Attachment
	if doc.ID != "" {
		var err error
		if all, err = ses.index.Attachments(ctx, res.Store.Key, doc.ID); err != nil {
			return docindex.Attachment{}, err
		}
	}
	var found *docindex.Attachment
	var names []string
	for i, att := range all {
		if i == 0 || att.Name != all[i-1].Name {
			names = append(names, att.Name)
		}
		if att.Name == name && (found == nil || path.Dir(att.Path) == path.Dir(doc.Path)) {
			found = &all[i]
		}
	}
	if found != nil {
		return *found, nil
	}
	missing := fault.CodeNotFound.New(fmt.Sprintf("%s has no attachment %q", documentLabel(*doc), name),
		ses.orSync("name an attachment with its extension, without the document's id", res.Store))
	if len(names) == 0 {
		return docindex.Attachment{}, missing
	}
	return docindex.Attachment{}, missing.WithValidValues(names...)
}

func documentLabel(d Document) string {
	if d.Address == (docaddress.Address{}) {
		return d.ID
	}
	return d.Address.String()
}

// writeCopy writes a file under the agent root. The caller holds the repository's
// lock, so that a store forgotten meanwhile leaves no copy behind.
func (s *Stores) writeCopy(dest string, data []byte, mode fs.FileMode) error {
	dir := filepath.Dir(dest)
	if err := xdg.Ensure(dir); err != nil {
		return s.agentErr(dir, fmt.Errorf("docstore: %w", err))
	}
	if err := atomicfile.Write(dest, data, mode); err != nil {
		return s.agentErr(dir, fmt.Errorf("docstore: %w", err))
	}
	return nil
}

// Page is one page of results, as docindex pages them, with the notices of the
// read. A Next cursor is valid only for the same request over an unchanged
// index; any other is CURSOR_INVALID.
type Page[T any] struct {
	docindex.Page[T]
	// Notices is as in Resolution.
	Notices []Notice
}

// Paging selects a page.
type Paging = docindex.Paging

// ListRequest is a listing of one directory.
type ListRequest struct {
	// Dir is an address, store:dir, or store: for the top of the store. Empty
	// is the top of every registered store of the tool's own kind, where one that
	// cannot be read is left out with a notice, unless no other is left. A store of
	// another kind is WRONG_KIND.
	Dir string
	// Recursive lists every document below Dir, and no directories.
	Recursive bool
	Paging
}

// Entry is one line of a listing: a directory when Document is nil.
type Entry struct {
	Store Store
	// Dir is the directory's path, or "" for a document.
	Dir string
	// Address is the canonical address of the document or directory, or zero
	// for a path that has none.
	Address  docaddress.Address
	Document *Document
}

// List returns the subdirectories of a directory, then its documents by order
// key, with ties broken by id. A directory exists when it holds a document at
// any depth, and any other is NOT_FOUND, so that a mistyped path is not taken
// for an empty directory. The top of a store always exists, and an empty one
// lists nothing.
func (s *Stores) List(ctx context.Context, req ListRequest) (Page[Entry], error) {
	cover := coverage{pick: s.pick(), rule: kindOwn, apart: true}
	dir := ""
	if req.Dir != "" {
		addr, err := s.parseAddress(req.Dir)
		if err != nil {
			return Page[Entry]{}, err
		}
		cover, dir = coverage{pick: s.pick(addr.Store()), rule: kindNamed}, addr.Path()
	}
	rd := newReading()
	var page Page[Entry]
	err := s.withIndex(ctx, rd, cover, func(ses *session) error {
		if err := ses.answerPartly(); err != nil {
			return err
		}
		found, err := ses.index.List(ctx, docindex.ListQuery{
			Stores: ses.keys(), Dir: dir, Recursive: req.Recursive, Paging: req.Paging,
		})
		if err != nil {
			return err
		}
		if dir != "" && found.Total == 0 {
			return ses.noDirectory(ctx, ses.covered[0], dir)
		}
		page = convert(found, func(e docindex.Entry) Entry {
			if e.Document != nil {
				d := ses.document(*e.Document)
				return Entry{Store: d.Store, Address: d.Address, Document: &d}
			}
			st := ses.reg.byKey(e.Store.Key)
			return Entry{Store: st, Dir: e.Dir, Address: address(st, e.Dir)}
		})
		return nil
	})
	return paged(page, rd, err)
}

// noDirectory is the NOT_FOUND of a directory of st that holds no document.
func (ses *session) noDirectory(ctx context.Context, st Store, dir string) error {
	docs, err := ses.index.Candidates(ctx, []string{st.Key})
	if err != nil {
		return err
	}
	vocabulary := ses.stores.settings.Vocabulary
	label := address(st, dir).String()
	if slices.ContainsFunc(docs, func(c docindex.Candidate) bool { return c.Address == dir }) {
		return fault.CodeNotFound.New(label+" is a document, not a directory", vocabulary.readFix(label))
	}
	// It starts at dir itself, which another process can have indexed since the listing.
	nearest := dir
	for nearest != "" && !slices.ContainsFunc(docs, func(c docindex.Candidate) bool {
		return strings.HasPrefix(c.Address, nearest+"/")
	}) {
		nearest = nearest[:max(strings.LastIndexByte(nearest, '/'), 0)]
	}
	return fault.CodeNotFound.New("no document is in "+label,
		ses.orSync(vocabulary.listFix(address(st, nearest).String()), st))
}

// SearchRequest is a full-text search.
type SearchRequest struct {
	// Terms is plain words, never a query language. A match holds every one.
	Terms string
	// Stores limits the search to the stores named, by name or alias. Empty is
	// every registered store of the tool's own kind, as for ListRequest.Dir. One of
	// another kind is WRONG_KIND.
	Stores []string
	Paging
}

// Search returns the documents that match, best first.
func (s *Stores) Search(ctx context.Context, req SearchRequest) (Page[Document], error) {
	rd := newReading()
	var page Page[Document]
	cover := coverage{pick: s.pick(req.Stores...), rule: kindOwn, apart: true}
	if len(req.Stores) > 0 {
		cover.rule, cover.apart = kindNamed, false
	}
	err := s.withIndex(ctx, rd, cover, func(ses *session) error {
		if err := ses.answerPartly(); err != nil {
			return err
		}
		found, err := ses.index.Search(ctx, docindex.SearchQuery{
			Stores: ses.keys(), Input: req.Terms, Paging: req.Paging,
		})
		if err != nil {
			return err
		}
		page = convert(found, ses.document)
		return nil
	})
	return paged(page, rd, err)
}

// paged is a page with the notices of its read, which ride on its error too.
func paged[T any](page Page[T], rd *reading, err error) (Page[T], error) {
	if err != nil {
		page = Page[T]{}
	}
	page.Notices = rd.notices
	return page, carry(err, page, rd.notices)
}

func convert[A, B any](p docindex.Page[A], item func(A) B) Page[B] {
	out := Page[B]{Page: docindex.Page[B]{Offset: p.Offset, Total: p.Total, Next: p.Next}}
	for _, a := range p.Items {
		out.Items = append(out.Items, item(a))
	}
	return out
}
