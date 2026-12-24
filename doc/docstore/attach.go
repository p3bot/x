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
	// for an image.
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
func (s *Stores) Attach(ctx context.Context, p, source, name string) (Attached, error) {
	co, err := s.openCheckout(ctx, p)
	if err != nil {
		return Attached{}, err
	}
	switch {
	case co.rec.Kind == kindConfig:
		return Attached{}, invalidArgument("a config checkout takes no attachments", "name the checkout of a document")
	case co.rec.Base == "":
		return Attached{}, s.errUnfinished(co)
	case co.settings.ReadOnly:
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

	out := Attached{Name: attachment, Path: filepath.Join(co.dir, filename), Link: link(attachment, filename)}
	err = s.withStore(ctx, co.st.Key, func() error {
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
		err = atomicfile.Create(out.Path, data, 0o600)
		if !errors.Is(err, fs.ErrExist) {
			return err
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
func (s *Stores) readAttachment(ctx context.Context, st Store, source string) ([]byte, error) {
	read := func() ([]byte, error) {
		var cfg docformat.Config
		err := s.withStore(ctx, st.Key, func() error {
			head, err := s.repo(st).head(ctx)
			if err != nil {
				return fmt.Errorf("store %s: %w", st.AddressName, err)
			}
			src, err := s.config(ctx, st, head)
			if err == nil {
				cfg, err = s.decodeConfig(st, src)
			}
			return err
		})
		if err != nil {
			return nil, err
		}
		return readSource(source, cfg.SizeCap)
	}
	data, err := read()
	if raised, capErr := s.raisedCap(ctx, nil, st, err); raised {
		data, err = read()
	} else {
		err = capErr
	}
	return data, err
}

func (v Vocabulary) attachNameFix() string {
	if v.AttachNameFlag == "" {
		return "give the attachment another name"
	}
	return "give the attachment another name with " + v.AttachNameFlag + " <name>.<extension>"
}

// readSource reads a file to attach, and no more of it than the cap allows.
func readSource(source string, sizeCap int64) (_ []byte, err error) {
	f, err := os.Open(source)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fault.CodeNotFound.New(fmt.Sprintf("there is no file %s to attach", source), "check the path of the file")
	}
	if err != nil {
		return nil, fmt.Errorf("docstore: read attachment: %w", err)
	}
	defer func() { err = join(err, f.Close()) }()
	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("docstore: read attachment: %w", err)
	}
	if info.IsDir() {
		return nil, invalidArgument(fmt.Sprintf("%s is a directory", source), "attach one file at a time")
	}
	data, err := readAtMost(f, filepath.Base(source), sizeCap, sizeCap)
	if _, ok := errors.AsType[*fault.Error](err); ok {
		return nil, err
	}
	if err != nil {
		return nil, fmt.Errorf("docstore: read attachment: %w", err)
	}
	return data, nil
}

// readAtMost reads at most one byte more than limit. A longer read is TOO_LARGE
// for name, and the message names sizeCap, the store's cap.
func readAtMost(r io.Reader, name string, limit, sizeCap int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errTooLarge(name, sizeCap)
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
	co, err := s.openCheckout(ctx, p)
	if err != nil {
		return Diff{}, err
	}
	var out Diff
	err = s.withStore(ctx, co.st.Key, func() error {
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
		return s.withChanges(ctx, co.st, co.rec.Base, e.changes(), func(index string) error {
			out.Text, err = r.git.Run(ctx, gitcli.Command{Dir: r.dir, IndexFile: index, Args: []string{
				"diff-index", "--cached", "--patch", "--find-renames", "--no-ext-diff", "--no-textconv", "--no-color",
				"--relative=" + docformat.StoreDir + "/", co.rec.Base,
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
