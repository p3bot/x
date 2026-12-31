package docstore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/p3bot/x/clikit/atomicfile"
	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/doc/docaddress"
	"github.com/p3bot/x/doc/docformat"
	"github.com/p3bot/x/git/gitcli"
)

// Attached is a file added to a checkout.
type Attached struct {
	// Checkout is the checkout, as a rebase that this call finished left it.
	Checkout CheckoutInfo
	// Name is the attachment's name, as a read of it takes.
	Name string
	// Path is the copy in the checkout.
	Path string
	// Link is the markdown that links to it from the document, an image link
	// for an image. It is empty where the store's documents are not markdown.
	Link string
	// Existing reports that the checkout already held the same file.
	Existing bool
	// Rebase is the interrupted rebase that this call finished, or nil. An error
	// after it was finished carries an Attached that holds only this and
	// Checkout, with fault.WithResult.
	Rebase *Rebase
}

// Attach copies the file at source into the checkout that p, any path in its
// directory, names. name is the attachment's name, or empty for source's own;
// either is normalised. Attach only adds: a different file under that name is
// NAME_TAKEN.
//
// source can be a pipe. When ctx ends while it is being opened or read, Attach
// returns at once and attaches nothing, but a goroutine that is blocked on it can
// stay until a writer opens the pipe, writes to it, or closes it.
func (s *Stores) Attach(ctx context.Context, p, source, name string) (Attached, error) {
	co, err := s.openFor(ctx, nil, p, useEdit)
	if err != nil {
		return Attached{}, err
	}
	switch {
	case co.rec.Kind == kindConfig:
		return Attached{}, invalidArgument("a config checkout takes no attachments", "name the checkout of a document")
	case co.rec.Base == "":
		return Attached{}, s.errUnfinished(co)
	case co.settings.readOnly():
		return Attached{}, s.errReadOnlyMachine(co.st)
	}
	wanted := name
	if wanted == "" {
		wanted = filepath.Base(source)
	}
	attachment, err := docaddress.AttachmentName(wanted)
	if err != nil {
		return Attached{}, errFilename(wanted, expectedAttachment(co.rec.ID, wanted, wanted+filepath.Ext(source)),
			s.settings.Vocabulary.attachNameFix()).WithCause(err)
	}
	filename, err := docformat.AttachmentFilename(co.rec.ID, attachment)
	if err != nil {
		return Attached{}, fmt.Errorf("docstore: %w", err)
	}
	data, err := s.readAttachment(ctx, co.st, source)
	if err != nil {
		return Attached{}, err
	}

	out := Attached{Name: attachment, Path: filepath.Join(co.dir, filename)}
	if co.kind.Syntax == docformat.SyntaxMarkdown {
		out.Link = link(attachment, filename)
	}
	err = s.withStore(ctx, co.st, func() error {
		var err error
		out.Rebase, err = s.finishRebase(ctx, co)
		out.Checkout = co.info()
		if err != nil {
			return err
		}
		if err := s.unmoved(co); err != nil {
			return err
		}
		if !present(co.dir) {
			return s.errDocumentMissing(co)
		}
		err = atomicfile.Create(out.Path, data, s.mode(co.rec))
		if !errors.Is(err, fs.ErrExist) {
			return s.agentErr(co.dir, err)
		}
		held, err := os.ReadFile(out.Path)
		if err != nil {
			return fmt.Errorf("docstore: read checkout: %w", err)
		}
		if out.Existing = bytes.Equal(held, data); !out.Existing {
			return CodeNameTaken.New(fmt.Sprintf("the checkout already holds a different file as %s", filename),
				s.settings.Vocabulary.attachNameFix()+", or overwrite "+out.Path+" to replace it")
		}
		return nil
	})
	if err != nil && out.Rebase != nil {
		return withResult(Attached{Checkout: out.Checkout, Rebase: out.Rebase}, err)
	}
	if err != nil {
		return Attached{}, err
	}
	return out, nil
}

// readAttachment reads a file to attach, within the size cap at the clone's
// head. A file over it is judged again at the head of a hosted store's host,
// which the checkin enforces the cap at, as an old clone would refuse it on every
// try. With the host down, the clone's cap stands.
func (s *Stores) readAttachment(ctx context.Context, st Store, source string) (_ []byte, err error) {
	sizeCap, err := s.attachmentCap(ctx, st)
	if err != nil {
		return nil, err
	}
	f, err := openSource(ctx, source)
	if err != nil {
		return nil, err
	}
	defer func() { err = join(err, f.Close()) }()
	name := filepath.Base(source)
	data, err := readSource(ctx, f, name, sizeCap)
	raised, err := s.raisedCap(ctx, nil, st, err)
	if !raised {
		return data, err
	}
	if sizeCap, err = s.attachmentCap(ctx, st); err != nil {
		return nil, err
	}
	// A pipe gives its bytes only once, so this goes on from those already read.
	return readSource(ctx, io.MultiReader(bytes.NewReader(data), f), name, sizeCap)
}

// attachmentCap is the size cap at the head of the store's clone.
func (s *Stores) attachmentCap(ctx context.Context, st Store) (int64, error) {
	var cfg docformat.Config
	err := s.withStore(ctx, st, func() error {
		head, err := s.repo(st).head(ctx)
		if err != nil {
			return fmt.Errorf("store %s: %w", st.AddressName, err)
		}
		src, err := s.config(ctx, st, st.at(head))
		if err == nil {
			cfg, err = s.decodeConfig(st, src)
		}
		return err
	})
	return cfg.SizeCap, err
}

func (v Vocabulary) attachNameFix() string {
	if v.AttachNameFlag == "" {
		return "give the attachment another name"
	}
	return "give the attachment another name with " + v.AttachNameFlag + " <name>.<extension>"
}

// openSource opens a file to attach, or returns the cause of ctx when that ends
// first.
func openSource(ctx context.Context, source string) (*os.File, error) {
	f, err := untilDone(ctx, func() (*os.File, error) { return os.Open(source) }, func(f *os.File) { _ = f.Close() })
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fault.CodeNotFound.New(fmt.Sprintf("there is no file %s to attach", source), "check the path of the file")
	}
	if err != nil {
		return nil, fmt.Errorf("docstore: read attachment: %w", err)
	}
	info, err := f.Stat()
	if err != nil {
		return nil, join(fmt.Errorf("docstore: read attachment: %w", err), f.Close())
	}
	if info.IsDir() {
		return nil, join(invalidArgument(fmt.Sprintf("%s is a directory", source), "attach one file at a time"), f.Close())
	}
	return f, nil
}

// readSource reads a file to attach as readAtMost does, or returns the cause of
// ctx when that ends first.
func readSource(ctx context.Context, r io.Reader, name string, sizeCap int64) ([]byte, error) {
	data, err := untilDone(ctx, func() ([]byte, error) { return readAtMost(r, name, sizeCap, sizeCap) }, nil)
	if _, ok := errors.AsType[*fault.Error](err); ok {
		return data, err
	}
	if err != nil {
		return nil, fmt.Errorf("docstore: read attachment: %w", err)
	}
	return data, nil
}

// untilDone returns what work returns, or the cause of ctx when that ends first.
// Opening or reading a pipe cannot always be stopped, so work is then left to
// end on its own, and discard, unless nil, is given what it returns with no error.
func untilDone[T any](ctx context.Context, work func() (T, error), discard func(T)) (T, error) {
	type result struct {
		value T
		err   error
	}
	// Unbuffered, so that a result is either received or discarded.
	done := make(chan result)
	go func() {
		value, err := work()
		select {
		case done <- result{value, err}:
		case <-ctx.Done():
			if err == nil && discard != nil {
				discard(value)
			}
		}
	}()
	select {
	case got := <-done:
		return got.value, got.err
	case <-ctx.Done():
		var none T
		return none, context.Cause(ctx)
	}
}

// readAtMost reads at most one byte more than limit. A longer read is TOO_LARGE
// for name, with what was read, and the message names sizeCap, the store's cap.
func readAtMost(r io.Reader, name string, limit, sizeCap int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return data, errTooLarge(name, sizeCap)
	}
	return data, nil
}

func link(name, filename string) string {
	text := fmt.Sprintf("[%s](%s)", name, filename)
	ext := strings.TrimPrefix(filepath.Ext(filename), ".")
	if slices.Contains([]string{"apng", "avif", "bmp", "gif", "ico", "jpeg", "jpg", "png", "svg", "webp"}, ext) {
		return "!" + text
	}
	return text
}

// Diff is what a checkin of a checkout would write.
type Diff struct {
	CheckoutInfo
	// Text is a unified diff of the files against the checkout's base, with
	// their stored filenames, or empty when none changed.
	Text []byte
	// Staged reports staged metadata, which Text does not show.
	Staged bool
	// StagedFields names the staged metadata fields, sorted. It is empty beside a
	// true Staged when an older version of this module staged them.
	StagedFields []string
	// Unchanged reports that a checkin would commit nothing.
	Unchanged bool
	// Rebase is the interrupted rebase that this call finished, or nil. An error
	// after it was finished carries the Diff with fault.WithResult.
	Rebase *Rebase
}

// Diff compares the checkout that p, any path in its directory, names with the
// commit it was made from or last rebased onto.
func (s *Stores) Diff(ctx context.Context, p string) (Diff, error) {
	co, err := s.openFor(ctx, nil, p, useEdit)
	if err != nil {
		return Diff{}, err
	}
	var out Diff
	err = s.withStore(ctx, co.st, func() error {
		var err error
		out.Rebase, err = s.finishRebase(ctx, co)
		out.CheckoutInfo, out.Staged, out.StagedFields = co.info(), co.rec.StagedRow != "", co.rec.StagedFields
		if err != nil {
			return err
		}
		e, err := s.readEdit(ctx, co)
		if err != nil {
			return err
		}
		out.Unchanged = e.unchanged()
		r := s.repo(co.st)
		base := co.rec.base()
		return s.withChanges(ctx, co.st, base, e.changes(), func(index string) error {
			out.Text, err = r.git.Run(ctx, gitcli.Command{Dir: r.dir, IndexFile: index, Args: []string{
				"diff-index", "--cached", "--patch", "--find-renames", "--no-ext-diff", "--no-textconv", "--no-color",
				"--relative=" + base.path(""), base.commit,
			}})
			if err != nil {
				return fmt.Errorf("compare the checkout with its base: %w", err)
			}
			return nil
		})
	})
	if err != nil && out.Rebase != nil {
		return withResult(out, err)
	}
	if err != nil {
		return Diff{}, err
	}
	return out, nil
}
