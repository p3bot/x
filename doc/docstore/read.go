package docstore

import (
	"context"
	"fmt"
	"io/fs"
	"path"
	"path/filepath"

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
			return s.errNeverCheckedIn(res.Document.ID, live)
		}
		return use(ses, res, live)
	})
}

// errNeverCheckedIn is the NOT_FOUND of a document that the checkout live is
// creating. live is nil when that checkout has just ended.
func (s *Stores) errNeverCheckedIn(id string, live *LiveCheckout) error {
	message := fmt.Sprintf("document %s was never checked in", id)
	if live == nil {
		return fault.CodeNotFound.New(message, "run the command again, since the checkout that was creating it has just ended")
	}
	return fault.CodeNotFound.New(message+", and is being created at "+live.Path, s.settings.Vocabulary.checkedOutFix()).
		WithDetails(live.details()...)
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
// read. Repeat the same request with a Next cursor for the following page. A
// request that could select other results, or a changed index, is CURSOR_INVALID.
type Page[T any] struct {
	docindex.Page[T]
	// Notices is as in Resolution.
	Notices []Notice
}

// Paging selects a page.
type Paging = docindex.Paging

// SearchRequest is a full-text search.
type SearchRequest struct {
	// Terms is plain words, never a query language. A match holds every one.
	Terms string
	// Stores limits the search to the stores named, by name or alias. Empty is
	// every registered store of the tool's own kind, as for an empty
	// ListRequest.Filter. One of another kind is WRONG_KIND.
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
