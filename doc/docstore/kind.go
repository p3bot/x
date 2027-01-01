package docstore

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strings"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/doc/docaddress"
	"github.com/p3bot/x/doc/docformat"
)

// Kind is a tool's definition of the kind of store it works with. The tool reads
// and changes the documents of stores of that kind alone. Links between
// documents, and the management of stores, cover every kind.
type Kind struct {
	// StoreKind is written to the config.cue of each store the tool creates. A
	// store is always read by the kind in its own config.cue.
	docformat.StoreKind
	// NewDocument returns the content that the file of a new document starts with,
	// from the document's address. Nil starts it empty. It is never saved.
	NewDocument func(docaddress.Address) []byte
	// Executable makes the files of a document's checkout executable. The mode a
	// document is committed with does not change. It is never saved.
	Executable bool
}

// OtherKind is what a WRONG_KIND error found in a store that is not of the
// tool's kind.
type OtherKind struct {
	Store Store
	// Kind is the name of the store's kind.
	Kind string
	// ID is the id of the document, or of the lock with no document, or empty when
	// the store alone was named or the document has none.
	ID string
}

// WrongKindError is the cause of every WRONG_KIND error, from which a tool can
// word a fix that names the tool for each kind.
type WrongKindError struct {
	// Kind is the name of the running tool's kind.
	Kind string
	// Found is never empty. It has several only for an alias that several documents
	// hold.
	Found []OtherKind
}

func (e *WrongKindError) Error() string {
	parts := make([]string, len(e.Found))
	for i, f := range e.Found {
		if f.ID != "" {
			parts[i] = fmt.Sprintf("%s is of kind %s, in store %s", f.ID, f.Kind, f.Store.AddressName)
		} else {
			parts[i] = fmt.Sprintf("store %s is of kind %s", f.Store.AddressName, f.Kind)
		}
	}
	return strings.Join(parts, ", and ") + ", and this tool works with kind " + e.Kind
}

// errWrongKind refuses what was found in stores of other kinds.
func (s *Stores) errWrongKind(found ...OtherKind) error {
	found = slices.Compact(found)
	cause := &WrongKindError{Kind: s.kind.Name, Found: found}
	var stores, kinds, ids, fixes []string
	for _, f := range found {
		stores, kinds = append(stores, f.Store.AddressName), append(kinds, f.Kind)
		if f.ID != "" {
			ids = append(ids, f.ID)
		}
		fix := "use " + s.settings.Vocabulary.toolFor(f.Kind)
		if len(found) > 1 {
			fix = "for store " + f.Store.AddressName + ", " + fix
		}
		if !slices.Contains(fixes, fix) {
			fixes = append(fixes, fix)
		}
	}
	details := [][2]string{{"store", strings.Join(stores, ", ")}, {"kind", strings.Join(kinds, ", ")}}
	if len(ids) > 0 {
		details = append(details, [2]string{"id", strings.Join(ids, ", ")})
	}
	return CodeWrongKind.New(cause.Error(), strings.Join(fixes, "; ")).WithDetails(details...).WithCause(cause)
}

// errKindMismatch refuses a store whose kind has the name of the tool's own and
// another definition.
func (s *Stores) errKindMismatch(st Store, kind docformat.StoreKind) error {
	return CodeKindMismatch.New(
		fmt.Sprintf("store %s and this tool define the kind %s differently: the store as %s, and this tool as %s",
			st.AddressName, kind.Name, kind, s.kind.StoreKind),
		s.mismatchFix(st)).
		WithDetails([2]string{"store", st.AddressName}, [2]string{"store_kind", kind.String()}, [2]string{"tool_kind", s.kind.String()})
}

// mismatchFix never names a config checkout: which definition is wrong cannot be
// told here, and the wrong choice leaves every document unrecognised.
func (s *Stores) mismatchFix(st Store) string {
	fix := "ask the user which definition is right: if this tool's is out of date, upgrade this tool; if the store's is wrong, correct the kind in " +
		shown(st.configPath()) + " " + s.byGit(st)
	if st.hosted() {
		fix += ", and then " + s.settings.Vocabulary.syncFix(st)
	}
	return fix
}

// foreign reports a kind of another name than the tool's own.
func (s *Stores) foreign(kind docformat.StoreKind) bool { return kind.Name != s.kind.Name }

// refuseMismatch is KIND_MISMATCH for a kind that has the name of the tool's own
// and another definition.
func (s *Stores) refuseMismatch(st Store, kind docformat.StoreKind) error {
	if s.foreign(kind) || kind == s.kind.StoreKind {
		return nil
	}
	return s.errKindMismatch(st, kind)
}

// refuseKind refuses a store whose documents the tool does not work with.
func (s *Stores) refuseKind(st Store, kind docformat.StoreKind) error {
	if s.foreign(kind) {
		return s.errWrongKind(OtherKind{Store: st, Kind: kind.Name})
	}
	return s.refuseMismatch(st, kind)
}

// decodeKind returns the kind that a config.cue of st declares, or
// STORE_CONFIG_INVALID with all that is wrong with it.
func (s *Stores) decodeKind(st Store, src []byte) (docformat.StoreKind, error) {
	kind, err := docformat.DecodeKind(src)
	if err == nil {
		return kind, nil
	}
	if _, whole := s.decodeConfig(st, src); whole != nil {
		err = whole
	}
	return docformat.StoreKind{}, err
}

// kindAt returns the kind of st at a commit, whose config.cue the clone holds. The
// caller holds the repository's lock.
func (s *Stores) kindAt(ctx context.Context, st Store, at point) (docformat.StoreKind, error) {
	src, err := s.config(ctx, st, at)
	if err != nil {
		return docformat.StoreKind{}, err
	}
	return s.decodeKind(st, src)
}

// kindHeld is kindNow for a caller that holds the repository's lock.
func (s *Stores) kindHeld(ctx context.Context, st Store) (docformat.StoreKind, error) {
	head, err := s.repo(st).head(ctx)
	if err != nil {
		return docformat.StoreKind{}, fmt.Errorf("store %s: %w", st.AddressName, err)
	}
	return s.kindAt(ctx, st, st.at(head))
}

// kindNow returns the kind of st at its clone's head, and asks no host.
func (s *Stores) kindNow(ctx context.Context, st Store) (kind docformat.StoreKind, err error) {
	err = s.withStore(ctx, st, func() (err error) {
		kind, err = s.kindHeld(ctx, st)
		return err
	})
	return kind, err
}

// documentConfig returns the config.cue of st at head for an operation on its
// documents, which a store of another kind refuses. The caller holds the repository's
// lock.
func (s *Stores) documentConfig(ctx context.Context, st Store, head string) (docformat.Config, error) {
	src, err := s.config(ctx, st, st.at(head))
	if err != nil {
		return docformat.Config{}, err
	}
	kind, err := s.decodeKind(st, src)
	if err == nil {
		err = s.refuseKind(st, kind)
	}
	if err != nil {
		return docformat.Config{}, err
	}
	return s.decodeConfig(st, src)
}

// ownStore returns the kind of st when the tool works with its documents, and
// otherwise refuses it. A clone can be older than what the host now says of the
// kind, or have lost its config.cue, so a hosted store is refused only after a
// sync, or when that fails. The
// caller holds no lock.
func (s *Stores) ownStore(ctx context.Context, rd *reading, st Store) (docformat.StoreKind, error) {
	own := func() (docformat.StoreKind, error) {
		kind, err := s.kindNow(ctx, st)
		if err == nil {
			err = s.refuseKind(st, kind)
		}
		return kind, err
	}
	kind, err := own()
	if err == nil || ctx.Err() != nil || !st.hosted() || rd.unavailable(st) != nil {
		return kind, err
	}
	if _, syncErr := s.bringHead(ctx, rd, st); syncErr != nil {
		if ctx.Err() != nil {
			err = syncErr
		}
		return kind, err
	}
	return own()
}

// toolFor names the tool that works with stores of a kind.
func (v Vocabulary) toolFor(kind string) string {
	const role = "the tool for stores of kind "
	if tool := v.KindTools[kind]; tool != "" {
		return tool + ", " + role + kind
	}
	return role + kind
}

// extOf returns the store's extension from a file that is known to be a document
// there. In a store with an extension that is the last one of the name, and in a
// store with none a document's name has no dot.
func extOf(file string) docformat.Extension { return docformat.Extension(path.Ext(file)) }

// idOf returns the id that a file's name starts with, or "", which no extension
// changes.
func idOf(file string) string { return docformat.Extension("").Classify(file).ID }

// isAttachment reports whether a file is named as an attachment, which no
// extension changes.
func isAttachment(file string) bool {
	return docformat.Extension("").Classify(file).Class == docformat.ClassAttachment
}

// mode is the permissions of a file in a checkout.
func (s *Stores) mode(rec record) fs.FileMode {
	if s.kind.Executable && rec.Kind != kindConfig {
		return 0o700
	}
	return 0o600
}

// checkoutUse is what an operation does with the checkout it opens.
type checkoutUse int

const (
	// useEdit reads or changes a document checkout, which needs a store of the
	// tool's own kind.
	useEdit checkoutUse = iota
	// useEnd discards it. A store whose kind cannot be read, or is defined
	// otherwise, does not stop that, so that no edit or lock is stranded.
	useEnd
)

// openFor is openCheckout, then holdKind.
func (s *Stores) openFor(ctx context.Context, rd *reading, p string, use checkoutUse) (*checkout, error) {
	co, err := s.openCheckout(ctx, p)
	if err != nil {
		return nil, err
	}
	if err := s.holdKind(ctx, rd, co, use); err != nil {
		return nil, err
	}
	return co, nil
}

// holdKind holds an operation on an open checkout to the tool's own kind, and sets
// the checkout's. A document checkout in a store of another kind is refused with the
// document's id.
func (s *Stores) holdKind(ctx context.Context, rd *reading, co *checkout, use checkoutUse) error {
	if co.rec.Kind == kindConfig {
		return nil
	}
	if use == useEnd {
		kind, err := s.kindNow(ctx, co.st)
		if ctx.Err() != nil {
			return err
		}
		if err != nil || !s.foreign(kind) {
			return nil
		}
	}
	kind, err := s.ownStore(ctx, rd, co.st)
	switch {
	case err == nil:
		co.kind = kind
	case hasCode(err, CodeWrongKind):
		return s.errWrongKind(OtherKind{Store: co.st, Kind: kind.Name, ID: co.rec.ID})
	case use == useEnd && ctx.Err() == nil:
	default:
		return err
	}
	return nil
}

// errOtherExtension refuses to check in a document whose checkout was made while
// the store's documents had another extension.
func (s *Stores) errOtherExtension(co *checkout, now docformat.Extension) error {
	v := s.settings.Vocabulary
	return fault.CodeConflict.New(
		fmt.Sprintf("the documents of store %s now have the extension %q, and %s was checked out when they had %q", co.st.AddressName, now, co.label(), co.rec.ext()),
		steps(co.copyOut(), command(v.Discard, "discard the checkout", arg(co.dir)), "apply the edit to a new checkout or a new document"))
}

var errNoKind = errors.New("docstore: a tool must define the kind of its stores in Options")
