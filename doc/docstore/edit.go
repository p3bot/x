package docstore

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/doc/docaddress"
	"github.com/p3bot/x/doc/docformat"
)

// edit is a checkout's files as they are now, beside those it was made from.
// Their names are valid, and the body is among them.
type edit struct {
	co *checkout
	// files holds the contents by fileSet key.
	files map[string][]byte
	// body is the body's filename in the checkout.
	body     string
	base     fileSet
	baseData map[string][]byte
}

// readEdit reads the checkout's files and its base. It refuses a checkout that
// another command ended or changed since it was opened, a file whose name the
// store cannot hold, an attachment over the size it can be committed at, and a
// checkout with no body. The caller holds the repository's lock, so nothing
// docstore writes to the checkout is seen half done.
func (s *Stores) readEdit(ctx context.Context, co *checkout) (*edit, error) {
	if err := s.unmoved(co); err != nil {
		return nil, err
	}
	if co.rec.Base == "" {
		return nil, s.errUnfinished(co)
	}
	e := &edit{co: co, files: map[string][]byte{}, base: fileSet{}}
	r := s.repo(co.st)
	// The base is known before the checkout is read, so an attachment can be
	// bounded by the larger of the head's cap and its own base size.
	sizeCap, limited, err := s.headSizeCap(ctx, co)
	if err != nil {
		return nil, err
	}
	if co.rec.Kind != kindNew {
		t, err := r.tree(ctx, co.rec.base())
		if err != nil {
			return nil, err
		}
		e.base = t.files(co.rec)
	}
	var sizes map[string]int64
	if limited {
		ids := make([]string, 0, len(e.base))
		for _, f := range e.base {
			ids = append(ids, f.blob)
		}
		if sizes, err = r.blobSizes(ctx, ids); err != nil {
			return nil, err
		}
	}
	entries, err := os.ReadDir(co.dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("docstore: read checkout: %w", err)
	}
	held := slices.ContainsFunc(entries, func(entry fs.DirEntry) bool { return isBody(co.rec, entry.Name()) })
	if !held {
		if err := errWhichBody(co.rec, entries); err != nil {
			return nil, err
		}
	}
	for _, entry := range entries {
		key, err := s.key(co.rec, entry.Name(), held)
		if err != nil {
			return nil, err
		}
		if !entry.Type().IsRegular() {
			return nil, CodeInvalidFilename.New(fmt.Sprintf("%s in the checkout is not a regular file", entry.Name()),
				"replace it with a file, or remove it").WithDetails([2]string{"filename", entry.Name()})
		}
		if key == bodyKey {
			if e.body != "" {
				return nil, CodeInvalidFilename.New(
					fmt.Sprintf("%s and %s are both the document of this checkout", e.body, entry.Name()),
					"keep one of them and remove the other").WithDetails([2]string{"filename", e.body})
			}
			e.body = entry.Name()
		}
		file := filepath.Join(co.dir, entry.Name())
		if limited && key != bodyKey {
			limit := sizeCap
			if was, ok := e.base[key]; ok {
				limit = max(limit, sizes[was.blob])
			}
			e.files[key], err = readLimitedFile(file, entry.Name(), limit, sizeCap)
		} else {
			e.files[key], err = os.ReadFile(file)
		}
		if err != nil {
			return nil, err
		}
	}
	if e.body == "" {
		return nil, s.errDocumentMissing(co)
	}
	e.baseData, err = r.contents(ctx, e.base)
	return e, err
}

// headSizeCap is the attachment cap at the store's head. limited is false for
// a config checkout, and when config.cue is missing or does not decode: there
// is then no cap to judge by, and an unchanged checkin or a diff still reads.
// Any other failure to read the head is returned.
func (s *Stores) headSizeCap(ctx context.Context, co *checkout) (sizeCap int64, limited bool, err error) {
	if co.rec.Kind == kindConfig {
		return 0, false, nil
	}
	r := s.repo(co.st)
	head, err := r.head(ctx)
	if err != nil {
		return 0, false, err
	}
	src, err := s.config(ctx, co.st, co.st.at(head))
	if configUnusable(err) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	cfg, err := s.decodeConfig(co.st, src)
	if configUnusable(err) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return cfg.SizeCap, true, nil
}

// configUnusable reports a config.cue that is missing or does not decode.
func configUnusable(err error) bool {
	coded, ok := errors.AsType[*fault.Error](err)
	return ok && (coded.Code() == CodeStoreConfigMissing.String() || coded.Code() == CodeStoreConfigInvalid.String())
}

// readLimitedFile reads path, and no more than one byte past limit. More than
// that is TOO_LARGE naming the store's cap.
func readLimitedFile(path, name string, limit, sizeCap int64) (data []byte, err error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("docstore: read checkout: %w", err)
	}
	defer func() { err = join(err, f.Close()) }()
	data, err = readAtMost(f, name, limit, sizeCap)
	if _, ok := errors.AsType[*fault.Error](err); ok {
		return data, err
	}
	if err != nil {
		return nil, fmt.Errorf("docstore: read checkout: %w", err)
	}
	return data, nil
}

// key returns the fileSet key of a file in the checkout, or INVALID_FILENAME.
// held reports that the checkout has its document file, whose name no fix may
// then give to another file.
func (s *Stores) key(rec record, name string, held bool) (string, error) {
	if isBody(rec, name) {
		return bodyKey, nil
	}
	original := path.Base(rec.Path)
	if rec.Kind == kindConfig {
		return "", errFilename(name, original, "remove it; a config checkout holds only "+original)
	}
	c := rec.ext().Classify(name)
	own := c.ID == rec.ID
	if own && c.Class == docformat.ClassAttachment {
		return name, nil
	}
	if !maybeBody(rec, name) {
		expected := expectedAttachment(rec.ID, name)
		if own && c.Suggestion != "" {
			expected = c.Suggestion
		}
		return "", errFilename(name, expected, "rename the file, or remove it from the checkout")
	}
	rest := strings.TrimPrefix(name, rec.ID+"-")
	if held {
		return "", errFilename(name, expectedAttachment(rec.ID, rest),
			"remove the file, or rename it to make it an attachment; the checkout already has its document")
	}
	// With no document file, the only file with its extension is the document under another
	// name. errWhichBody has refused more than one.
	if rec.Kind == kindDocument {
		fix := "give the file its name back"
		if own && c.Class == docformat.ClassDocument {
			fix += ", and after the checkin " +
				command(s.settings.Vocabulary.Move, "move the document", arg(rec.ID), choice("<new address>")) + " to rename it"
		}
		return "", errFilename(name, original, fix)
	}
	if c.Class == docformat.ClassDocument {
		return "", errFilename(name, expectedDocument(rec, c.Name), "give the file its id back; a document's id never changes")
	}
	return "", errFilename(name, expectedDocument(rec, strings.TrimSuffix(rest, path.Ext(rest))), "rename the file")
}

// isBody reports whether name is one that the checkout's document, or its
// config.cue, can have.
func isBody(rec record, name string) bool {
	original := path.Base(rec.Path)
	if rec.Kind == kindConfig || rec.Kind == kindDocument {
		return name == original
	}
	if c := rec.ext().Classify(name); c.ID == rec.ID && c.Class == docformat.ClassDocument {
		return true
	}
	// An unregistered document keeps its name until its first checkin, which must
	// be able to give it that name.
	return rec.Kind == kindUnregistered && name == original && docaddress.CheckName(rec.ext().Stem(name)) == nil
}

// maybeBody reports whether a file that is not the checkout's document by name
// can be it under another one: it has the extension of the store's documents, and
// is not named as an attachment.
func maybeBody(rec record, name string) bool {
	return rec.Kind != kindConfig && strings.EqualFold(path.Ext(name), string(rec.ext())) &&
		!strings.HasPrefix(strings.TrimPrefix(name, rec.ID+"-"), docaddress.ReservedPrefix)
}

// errWhichBody refuses a checkout with no document file that holds several files
// which can be it, or returns nil. Only the holder knows which one is, and a
// guess would commit another file as the document.
func errWhichBody(rec record, entries []fs.DirEntry) error {
	var names []string
	for _, entry := range entries {
		if entry.Type().IsRegular() && maybeBody(rec, entry.Name()) {
			names = append(names, entry.Name())
		}
	}
	if len(names) < 2 {
		return nil
	}
	expected := expectedDocument(rec, "")
	if rec.Kind == kindDocument {
		expected = path.Base(rec.Path)
	}
	return CodeInvalidFilename.New(
		fmt.Sprintf("the checkout has no file named %s, and any of these can be its document: %s", shown(expected), shownNames(names)),
		"rename the one that is the document to "+shown(expected)+", and rename each other one to "+
			rec.ID+"-"+docaddress.ReservedPrefix+"<name>"+cmp.Or(string(rec.ext()), ".<extension>")+" to make it an attachment, or remove it").
		WithDetails([2]string{"filename", expected})
}

// expectedDocument is the filename that the document of rec should have: one made
// from name where it can be, and otherwise the form of one.
func expectedDocument(rec record, name string) string {
	return expectedName(rec.ID, name, rec.ext())
}

func expectedName(id, name string, ext docformat.Extension) string {
	// Only an attachment's name is normalised, and it needs some extension.
	const probe = ".x"
	if normal, err := docaddress.AttachmentName(name + probe); err == nil {
		return id + "-" + strings.TrimSuffix(normal, probe) + string(ext)
	}
	return id + "-<name>" + string(ext)
}

func expectedAttachment(id string, names ...string) string {
	for _, name := range names {
		if _, rest, ok := strings.Cut(name, "-"+docaddress.ReservedPrefix); ok && docaddress.IsID(strings.SplitN(name, "-", 2)[0]) {
			name = rest
		}
		if normal, err := docaddress.AttachmentName(name); err == nil {
			return id + "-" + docaddress.ReservedPrefix + normal
		}
	}
	return id + "-" + docaddress.ReservedPrefix + "<name>.<extension>"
}

func errFilename(name, expected, fix string) *fault.Error {
	return CodeInvalidFilename.New(fmt.Sprintf("the store cannot take a file named %q here; the name should be %s", name, expected), fix).
		WithDetails([2]string{"filename", expected})
}

func (s *Stores) errUnfinished(co *checkout) *fault.Error {
	return CodeDocumentMissing.New(fmt.Sprintf("the checkout of %s never finished starting, so its files are not whole", co.label()),
		command(s.settings.Vocabulary.Discard, "discard it", arg(co.dir))+", then check out again")
}

func (s *Stores) errDocumentMissing(co *checkout) *fault.Error {
	v := s.settings.Vocabulary
	_, _, left := co.locate()
	fix := co.restoreOr(left, command(v.Discard, "discard the checkout", arg(co.dir))) + s.thenDelete(co)
	return CodeDocumentMissing.New(fmt.Sprintf("the checkout at %s has no %s", co.dir, path.Base(co.rec.Path)), fix)
}

// thenDelete is the step after a discard that deletes the document, or nothing
// for one that the head does not hold, which cannot be deleted.
func (s *Stores) thenDelete(co *checkout) string {
	if co.rec.Kind != kindDocument && co.rec.Kind != kindUnregistered {
		return ""
	}
	return ", and then " + command(s.settings.Vocabulary.Delete, "delete the document", arg(co.label())) + " if the document should go"
}

// checkEmptied refuses a document that the checkout left with no bytes, as a
// write that failed part-way does. One that was already empty is not refused, so
// that its metadata and attachments can still change.
func (s *Stores) checkEmptied(e *edit) error {
	co := e.co
	if co.rec.Kind == kindConfig || len(e.files[bodyKey]) > 0 || !e.differs(bodyKey) {
		return nil
	}
	v := s.settings.Vocabulary
	return CodeDocumentEmpty.New(fmt.Sprintf("%s in the checkout of %s is empty", shown(e.body), co.label()),
		"write the document's text to the file and "+command(v.Checkin, "check it in", arg(co.file()))+" again, or "+
			co.copyOut()+", then "+command(v.Discard, "discard the checkout", arg(co.dir))+s.thenDelete(co))
}

// differs reports whether the checkout changed the file at key.
func (e *edit) differs(key string) bool {
	mine, held := e.files[key]
	base, was := e.baseData[key]
	return held != was || !bytes.Equal(mine, base)
}

// changed returns the keys of the files the checkout changed, sorted.
func (e *edit) changed() []string {
	keys := map[string]bool{}
	for key := range e.files {
		keys[key] = true
	}
	for key := range e.baseData {
		keys[key] = true
	}
	return slices.DeleteFunc(sortedKeys(keys), func(key string) bool { return !e.differs(key) })
}

// unchanged reports that a checkin has nothing to commit. A document with no
// committed row always has.
func (e *edit) unchanged() bool {
	return (e.co.rec.Kind == kindDocument || e.co.rec.Kind == kindConfig) && e.co.rec.StagedRow == "" && len(e.changed()) == 0
}

// onDisk reports whether the checkout's directory still holds exactly the files
// that were read. It takes any name, so a file that no checkin would accept is a
// change and not an error.
func (e *edit) onDisk() (bool, error) {
	entries, err := os.ReadDir(e.co.dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, fmt.Errorf("docstore: read checkout: %w", err)
	}
	read := map[string][]byte{}
	for key, data := range e.files {
		read[e.filename(key)] = data
	}
	if len(entries) != len(read) {
		return false, nil
	}
	for _, entry := range entries {
		want, ok := read[entry.Name()]
		if !ok || !entry.Type().IsRegular() {
			return false, nil
		}
		// A different size cannot be the file that was read, so it is not loaded.
		info, err := entry.Info()
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("docstore: read checkout: %w", err)
		}
		if info.Size() != int64(len(want)) {
			return false, nil
		}
		data, err := os.ReadFile(filepath.Join(e.co.dir, entry.Name()))
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("docstore: read checkout: %w", err)
		}
		if !bytes.Equal(data, want) {
			return false, nil
		}
	}
	return true, nil
}

// filename is the name of the file at key in the checkout.
func (e *edit) filename(key string) string {
	if key == bodyKey {
		return e.body
	}
	return key
}

// bodyPath is where a checkin writes the body.
func (e *edit) bodyPath() string {
	rec := e.co.rec
	switch rec.Kind {
	case kindNew:
		return path.Join(path.Dir(rec.Path), e.body)
	case kindUnregistered:
		name := e.body
		if rec.ext().Classify(name).Class != docformat.ClassDocument {
			name = rec.ID + "-" + name
		}
		return path.Join(path.Dir(rec.Path), name)
	case kindDocument, kindConfig:
	}
	return rec.Path
}

// changes returns what a checkin writes besides the row.
func (e *edit) changes() []change {
	rec := e.co.rec
	var out []change
	if rec.Kind == kindUnregistered {
		out = append(out, change{path: rec.Path, remove: true})
	}
	if first := rec.Kind == kindNew || rec.Kind == kindUnregistered; first && !e.differs(bodyKey) {
		out = append(out, change{path: e.bodyPath(), mode: cmp.Or(e.base[bodyKey].mode, fileMode), data: e.files[bodyKey]})
	}
	for _, key := range e.changed() {
		was := e.base[key]
		c := change{path: was.path, mode: cmp.Or(was.mode, fileMode)}
		switch {
		case key == bodyKey:
			c.path = e.bodyPath()
		case c.path == "":
			c.path = path.Join(path.Dir(rec.Path), key)
		}
		data, held := e.files[key]
		c.data, c.remove = data, !held
		out = append(out, c)
	}
	return out
}

// The labels of the conflict markers a rebase writes, which tell them from
// markers that are a document's own text.
const (
	mineLabel = "docstore-checkout"
	baseLabel = "docstore-base"
	headLabel = "docstore-head"
)

func hasMarkers(data []byte) bool {
	for line := range bytes.Lines(data) {
		for _, marker := range []string{"<<<<<<< " + mineLabel, "||||||| " + baseLabel, ">>>>>>> " + headLabel} {
			if string(bytes.TrimRight(line, "\r\n")) == marker {
				return true
			}
		}
	}
	return false
}

// checkMarkers refuses a changed file that still holds a rebase's markers.
func (s *Stores) checkMarkers(e *edit) error {
	var names []string
	for _, key := range e.changed() {
		if hasMarkers(e.files[key]) {
			names = append(names, e.filename(key))
		}
	}
	if len(names) == 0 {
		return nil
	}
	return CodeConflictMarkers.New("conflict markers are still in "+strings.Join(names, ", "),
		"choose the text to keep between each pair of markers and remove the markers, then "+s.settings.Vocabulary.againFix())
}
