package docstore

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/p3bot/x/doc/docaddress"
	"github.com/p3bot/x/doc/docformat"
	"github.com/p3bot/x/doc/docindex"
	"github.com/p3bot/x/git/gitlock"
)

// Metadata is what a store knows of a document besides its body.
type Metadata struct {
	// Resolution is the document, with its title, modified time, and author.
	Resolution
	// Commit is the head the metadata was read at.
	Commit string
	// Fields is the built-in fields the row holds in their fixed order, then
	// every field of the store's schema in schema order, then the row's other
	// fields as stored. With a ConfigErr it is the row's fields as stored. A
	// document never committed has only the fields staged for it.
	Fields []MetaField
	// ConfigErr is why the store's schema is not known, or nil.
	ConfigErr   error
	Attachments []AttachmentInfo
	BackLinks   []BackLinks
	// LinksErr is why BackLinks may lack the links from some stores, which it
	// names, and why a target in one of them could not be looked up, or nil when
	// every store was read.
	LinksErr error
	// Live is the checkout editing the document on this machine, or nil.
	Live *LiveCheckout
	// LiveErr is why it could not be told whether Live has lost its lock, or nil.
	// The checkout is then treated as live.
	LiveErr error
}

// MetaField is one metadata field of a document.
type MetaField struct {
	Name string
	// Type is empty for a field the schema does not declare.
	Type docformat.FieldType
	// Value is the committed value, or the zero Value for none.
	Value docformat.Value
	// Staged reports that the live checkout changes the field to StagedValue, or
	// removes it when that is the zero Value.
	Staged      bool
	StagedValue docformat.Value
	// Links is the document of each id in Value, in its order, and StagedLinks that
	// of each in StagedValue, for a field that the schema declares as a relation. An
	// item that is not an id has none.
	Links, StagedLinks []Link
}

// Link is the target of a relation. With no Address and no Err, its id is in no
// store that was read. Beside a Metadata.LinksErr it can still be in a store that
// the error names, whose index did not hold it when last built. When several documents have the id, it is the first of them by
// store.
type Link struct {
	DocumentRef
	// Err is why the target could not be looked up: the store that holds it, or
	// that may, cannot be read. Only the ID is then set.
	Err error
}

// AttachmentInfo describes an attachment.
type AttachmentInfo struct {
	// Name is the name GetAttachment takes.
	Name string
	// Size is in bytes, or nil when it is not known: a hosted store's clone that
	// lacks the attachment learns its size only from the host.
	Size      *int64
	MediaType string
}

// DocumentRef names a document of any kind, and never holds its text. Its Address
// is zero for a path that has none.
type DocumentRef struct {
	Address docaddress.Address
	ID      string
	// Title is empty for a document with none.
	Title string
	// Kind is the name of its store's kind.
	Kind string
}

func (d Document) ref() DocumentRef {
	return DocumentRef{Address: d.Address, ID: d.ID, Title: d.Title, Kind: d.Kind.Name}
}

// BackLinks is the documents, of every registered store, that name a document
// in one relation field.
type BackLinks struct {
	Field     string
	Documents []DocumentRef
}

// MetaGet returns the metadata of the document that in names, with what its live
// checkout on this machine has staged. Of the store's config.cue it needs only the
// kind, and another store that cannot be read costs only the links from and to it.
func (s *Stores) MetaGet(ctx context.Context, in Input) (Metadata, error) {
	rd := newReading()
	out, err := s.metaGet(ctx, rd, in)
	if err != nil {
		out = Metadata{}
	}
	out.Notices = rd.notices
	return out, carry(err, out, rd.notices)
}

func (s *Stores) metaGet(ctx context.Context, rd *reading, in Input) (Metadata, error) {
	var out Metadata
	var rec *record
	staged := map[string]docformat.Value{}
	needs := func(ses *session, res Resolution) ([]treeFile, []treeFile, error) {
		t, err := s.repo(res.Store).tree(ctx, ses.heads[res.Store.Key])
		if err != nil {
			return nil, nil, err
		}
		return t.described(*res.Document)
	}
	err := s.withDocumentFiles(ctx, rd, in, AcceptFind, needs, func(ses *session, res Resolution) (err error) {
		st, doc := res.Store, *res.Document
		head := ses.heads[st.Key]
		out = Metadata{Resolution: res, Commit: head.commit}
		clear(staged)
		if rec, err = s.claimant(st.Key, claimOf(doc)); err != nil {
			return err
		}
		if rec != nil && rec.Base != "" && rec.StagedRow != "" {
			base, row, err := s.stagedRows(ctx, st, *rec)
			if err != nil {
				return err
			}
			for _, name := range changedFields(base, row) {
				staged[name] = row[name]
			}
		}
		schema, err := s.schemaAt(ctx, st, head)
		if configUnusable(err) {
			out.ConfigErr = err
		} else if err != nil {
			return err
		}
		if res.New {
			out.Fields = metaFields(schema, nil)
			return nil
		}
		return s.committedMetadata(ctx, doc, head, schema, ses.rd.spared[st.Key], &out)
	})
	if err != nil {
		return Metadata{}, err
	}
	// The links are to and from other stores, whose locks are never taken under
	// this one's. Nothing can name a document that has no id or was never committed.
	id := out.Document.ID
	if out.New {
		id = ""
	}
	var found linked
	if targets := out.targets(staged); id != "" || len(targets) > 0 {
		found, out.LinksErr = s.links(ctx, rd, id, targets)
		if err := out.LinksErr; err != nil && ctx.Err() != nil && errors.Is(err, ctx.Err()) {
			return Metadata{}, err
		}
		out.BackLinks = found.back
	}
	if rec != nil {
		// The host is asked only now, as no lock is held across a round trip.
		live, err := s.stillLive(ctx, out.Store, *rec)
		if err != nil && ctx.Err() != nil && errors.Is(err, ctx.Err()) {
			return Metadata{}, err
		}
		out.LiveErr = err
		if live || err != nil {
			out.Live = s.live(out.Store, *rec)
			out.markStaged(staged)
		}
	}
	if out.New {
		out.Fields = slices.DeleteFunc(out.Fields, func(f MetaField) bool { return !f.Staged })
	}
	for i := range out.Fields {
		if f := &out.Fields[i]; f.Type == docformat.FieldRelation {
			f.Links, f.StagedLinks = found.of(f.Value), found.of(f.StagedValue)
		}
	}
	return out, nil
}

// targets returns the ids that the relation fields hold or have staged.
func (m *Metadata) targets(staged map[string]docformat.Value) []string {
	var ids []string
	for _, f := range m.Fields {
		if f.Type == docformat.FieldRelation {
			ids = append(append(ids, linkedIDs(f.Value)...), linkedIDs(staged[f.Name])...)
		}
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}

func linkedIDs(v docformat.Value) []string {
	var ids []string
	for _, item := range v.Items() {
		if id, _ := item.Text(); docaddress.IsID(id) {
			ids = append(ids, id)
		}
	}
	return ids
}

// linked is what one pass over the stores found of a document's links.
type linked struct {
	back    []BackLinks
	targets map[string]Link
}

func (l linked) of(v docformat.Value) []Link {
	var out []Link
	for _, id := range linkedIDs(v) {
		out = append(out, l.targets[id])
	}
	return out
}

// markStaged adds the staged values to the fields.
func (m *Metadata) markStaged(staged map[string]docformat.Value) {
	for _, name := range sortedKeys(staged) {
		i := slices.IndexFunc(m.Fields, func(f MetaField) bool { return f.Name == name })
		if i < 0 {
			i = len(m.Fields)
			if rank := slices.Index(builtinFields, name); rank >= 0 && m.ConfigErr == nil {
				i = 0
				for i < len(m.Fields) {
					if at := slices.Index(builtinFields, m.Fields[i].Name); at < 0 || at > rank {
						break
					}
					i++
				}
			}
			m.Fields = slices.Insert(m.Fields, i, MetaField{Name: name})
		}
		m.Fields[i].Staged, m.Fields[i].StagedValue = true, staged[name]
	}
}

var builtinFields = []string{docformat.FieldCreated, docformat.FieldChanged, docformat.FieldOrder, docformat.FieldAliases}

// metaFields lists a row's fields as Metadata.Fields orders them. A nil schema
// is an unknown one.
func metaFields(schema docformat.Schema, stored []docformat.Field) []MetaField {
	var out []MetaField
	take := func(name string, typ docformat.FieldType, always bool) {
		i := slices.IndexFunc(stored, func(f docformat.Field) bool { return f.Name == name })
		if i >= 0 {
			out = append(out, MetaField{Name: name, Type: typ, Value: stored[i].Value})
		} else if always {
			out = append(out, MetaField{Name: name, Type: typ})
		}
	}
	if schema != nil {
		for _, name := range builtinFields {
			take(name, "", false)
		}
		for _, f := range schema {
			take(f.Name, f.Type, true)
		}
	}
	for _, f := range stored {
		if !slices.ContainsFunc(out, func(m MetaField) bool { return m.Name == f.Name }) {
			take(f.Name, "", false)
		}
	}
	return out
}

// schemaAt returns the store's schema at a commit, never nil without an error.
func (s *Stores) schemaAt(ctx context.Context, st Store, at point) (docformat.Schema, error) {
	src, err := s.config(ctx, st, at)
	if err != nil {
		return nil, err
	}
	cfg, err := s.decodeConfig(st, src)
	if err != nil {
		return nil, err
	}
	if cfg.Schema == nil {
		return docformat.Schema{}, nil
	}
	return cfg.Schema, nil
}

// committedMetadata reads into out what the document's own store holds of it at
// head, but for the sizes of the attachments whose blobs the read spared.
func (s *Stores) committedMetadata(ctx context.Context, doc Document, head point, schema docformat.Schema, spared map[string]bool, out *Metadata) error {
	r := s.repo(doc.Store)
	var stored []docformat.Field
	if doc.ID != "" {
		t, err := r.tree(ctx, head)
		if err != nil {
			return err
		}
		again := "run the command again"
		if doc.Store.hosted() {
			// A read is served from the clone until a sync is due.
			again = s.settings.Vocabulary.syncFix(doc.Store) + ", then " + again
		}
		if err := s.rowInPlace(doc.Store, t, doc.ID, documentLabel(doc), again); err != nil {
			return err
		}
		file, err := docformat.RowPath(doc.ID)
		if err != nil {
			return fmt.Errorf("docstore: %w", err)
		}
		// Document.RowError says why a row does not decode.
		if f, ok := t[file]; ok && doc.RowError == "" {
			contents, err := r.contents(ctx, fileSet{bodyKey: f})
			if err != nil {
				return err
			}
			if stored, err = docformat.RowFields(contents[bodyKey]); err != nil {
				return fmt.Errorf("docstore: %w", err)
			}
		}
		if out.Attachments, err = r.attachments(ctx, t, doc, spared); err != nil {
			return err
		}
	}
	out.Fields = metaFields(schema, stored)
	return nil
}

// attachments describes the attachments of doc, by name. The size of one whose
// blob is spared is unknown: asking git would make it fetch the blob.
func (r repo) attachments(ctx context.Context, t tree, doc Document, spared map[string]bool) ([]AttachmentInfo, error) {
	files := t.attachments(doc)
	ids := make([]string, 0, len(files))
	for _, f := range files {
		if !spared[f.blob] {
			ids = append(ids, f.blob)
		}
	}
	sizes, err := r.blobSizes(ctx, ids)
	if err != nil {
		return nil, err
	}
	var out []AttachmentInfo
	for _, key := range sortedKeys(files) {
		name := extOf(key).Classify(key).Name
		info := AttachmentInfo{Name: name, MediaType: mediaType(name)}
		if size, ok := sizes[files[key].blob]; ok {
			info.Size = &size
		}
		out = append(out, info)
	}
	return out, nil
}

// links returns the documents of every registered store that name id in a
// relation field, by field, and those that have the ids of targets. id may be
// empty for none. Where a store's config.cue is missing or invalid, a
// list that holds the id counts as a relation.
//
// A store that cannot be read hides nothing of the others: the links are then
// theirs, and the error names it. The caller holds no lock.
func (s *Stores) links(ctx context.Context, rd *reading, id string, targets []string) (links linked, err error) {
	ses, err := s.openSession(ctx, rd, s.pick())
	if err != nil {
		return linked{}, err
	}
	defer func() { err = join(err, ses.close()) }()
	var unread error
	err = ses.recovering(ctx, func() (err error) {
		links, unread, err = ses.links(ctx, id, targets)
		return err
	})
	return links, join(join(err, unread), ses.notices(ctx))
}

// links is Stores.links in one session. unread is why each store that could not be
// read was left out, and err is what stopped them all.
func (ses *session) links(ctx context.Context, id string, targets []string) (links linked, unread, err error) {
	// stops reports an error that is not of one store: damage to the index, which
	// a reset mends, or the end of ctx.
	stops := func(err error) bool {
		return (errors.Is(err, docindex.ErrCorrupt) && !ses.recovered) || (ctx.Err() != nil && errors.Is(err, ctx.Err()))
	}
	var read []string
	var failed []unreadStore
	for _, st := range ses.covered {
		_, err := ses.admit(ctx, st, kindRead)
		switch {
		case err == nil:
			read = append(read, st.Key)
		case stops(err):
			return linked{}, nil, err
		default:
			unread = join(unread, err)
			failed = append(failed, unreadStore{st, err})
		}
	}
	links.targets = make(map[string]Link, len(targets))
	for _, target := range targets {
		link := Link{DocumentRef: DocumentRef{ID: target}}
		docs, err := ses.documents(ses.index.ByID(ctx, read, target))
		if err != nil {
			return linked{}, unread, err
		}
		if len(docs) > 0 {
			link.DocumentRef = docs[0].ref()
		} else {
			for _, f := range failed {
				holds, err := ses.mayHold(ctx, f, target)
				if err != nil {
					return linked{}, unread, err
				}
				if holds {
					link.Err = f.err
					break
				}
			}
		}
		links.targets[target] = link
	}
	if len(read) == 0 || id == "" {
		return links, unread, nil
	}
	found, err := ses.index.BackLinks(ctx, read, id)
	if err != nil {
		return linked{}, unread, err
	}
	type schemaRead struct {
		schema docformat.Schema
		failed bool
	}
	schemas := map[string]schemaRead{}
	byField := map[string][]DocumentRef{}
	for _, l := range found {
		doc := ses.document(l.Document)
		known, done := schemas[doc.Store.Key]
		if !done {
			schema, err := ses.schema(ctx, doc.Store)
			known = schemaRead{schema: schema, failed: err != nil && !configUnusable(err)}
			if known.failed {
				if stops(err) {
					return linked{}, nil, err
				}
				unread = join(unread, fmt.Errorf("read the schema of store %s: %w", doc.Store.AddressName, err))
			}
			schemas[doc.Store.Key] = known
		}
		if known.failed {
			continue
		}
		if spec, _ := known.schema.Lookup(l.Field); known.schema == nil || spec.Type == docformat.FieldRelation {
			byField[l.Field] = append(byField[l.Field], doc.ref())
		}
	}
	for _, field := range sortedKeys(byField) {
		links.back = append(links.back, BackLinks{Field: field, Documents: byField[field]})
	}
	return links, unread, nil
}

// unreadStore is a store that a lookup of links left out, and why.
type unreadStore struct {
	st  Store
	err error
}

// mayHold reports whether a store that cannot be read may hold document id. The
// names in its tree tell, whatever its kind is, and without a tree, or where its
// directory is not its own, what its index last held. With neither, it may.
func (ses *session) mayHold(ctx context.Context, f unreadStore, id string) (bool, error) {
	st := f.st
	if !notHeld(f.err) {
		var t tree
		r := ses.stores.repo(st)
		err := ses.stores.withStore(ctx, st, func() error {
			head, err := r.head(ctx)
			if err == nil {
				t, err = r.tree(ctx, st.at(head))
			}
			return err
		})
		if err == nil {
			return t.namesDocument(id), nil
		}
		if ctx.Err() != nil {
			return false, err
		}
	}
	built, err := ses.index.Built(ctx, st.Key)
	if err != nil || built.Commit == "" {
		return true, err
	}
	docs, err := ses.index.ByID(ctx, []string{st.Key}, id)
	return len(docs) > 0, err
}

// schema returns a covered store's schema at the commit the session reads it at.
// The caller holds no lock.
func (ses *session) schema(ctx context.Context, st Store) (docformat.Schema, error) {
	s, commit := ses.stores, ses.heads[st.Key]
	var schema docformat.Schema
	err := s.fetching(ctx, ses.rd, func() (lacked lack, err error) {
		err = s.withStore(ctx, st, func() (err error) {
			lacked, err = s.lacking(ctx, st, func() ([]treeFile, error) { return s.repo(st).file(ctx, commit, docformat.ConfigFile) })
			if err == nil && lacked.none() {
				schema, err = s.schemaAt(ctx, st, commit)
			}
			return err
		})
		return lacked, err
	})
	return schema, err
}

// mediaType is fixed here for the types agents meet, since the mime package
// answers differently on each machine.
func mediaType(name string) string {
	switch strings.TrimPrefix(path.Ext(name), ".") {
	case "apng":
		return "image/apng"
	case "avif":
		return "image/avif"
	case "bmp":
		return "image/bmp"
	case "gif":
		return "image/gif"
	case "ico":
		return "image/vnd.microsoft.icon"
	case "jpeg", "jpg":
		return "image/jpeg"
	case "png":
		return "image/png"
	case "svg":
		return "image/svg+xml"
	case "webp":
		return "image/webp"
	case "css":
		return "text/css"
	case "csv":
		return "text/csv"
	case "htm", "html":
		return "text/html"
	case "md":
		return "text/markdown"
	case "log", "txt":
		return "text/plain"
	case "js", "mjs":
		return "text/javascript"
	case "xml":
		return "application/xml"
	case "json":
		return "application/json"
	case "yaml", "yml":
		return "application/yaml"
	case "pdf":
		return "application/pdf"
	case "gz":
		return "application/gzip"
	case "tar":
		return "application/x-tar"
	case "zip":
		return "application/zip"
	case "mp3":
		return "audio/mpeg"
	case "wav":
		return "audio/wav"
	case "mp4":
		return "video/mp4"
	case "webm":
		return "video/webm"
	}
	return "application/octet-stream"
}

// MetaSet sets a text or enum field of the document that in names, which must be
// its exact address, id, or alias.
//
// With a live checkout on this machine the change is staged there, and the next
// checkin commits it. Otherwise it is one commit, merged with whatever other
// writers changed in the document's metadata: a field they gave another value
// meanwhile is ROW_CONFLICT, and nothing is committed.
func (s *Stores) MetaSet(ctx context.Context, in Input, field, value string) (Written, error) {
	return s.writeField(ctx, in, fieldWrite{op: opSet, field: field, values: []string{value}})
}

// MetaUnset removes a text or enum field, as MetaSet sets one. It also removes a
// value of any shape whose field the schema does not declare.
func (s *Stores) MetaUnset(ctx context.Context, in Input, field string) (Written, error) {
	return s.writeField(ctx, in, fieldWrite{op: opUnset, field: field})
}

// MetaAdd adds items to a list or relation field in one write, as MetaSet does.
// Each value is split at its commas, and each part, without the whitespace
// around it, is an item. A part that is then empty is INVALID_VALUE, and nothing
// is written. A relation item is the exact address, id, or alias of a committed
// document, and is kept as its id.
func (s *Stores) MetaAdd(ctx context.Context, in Input, field string, values ...string) (Written, error) {
	return s.writeField(ctx, in, fieldWrite{op: opAdd, field: field, values: values})
}

// MetaRemove removes items from a list or relation field in one write, as
// MetaSet does. A value that is the exact text of an item the field holds removes
// that item alone, even one that is blank or padded or holds a comma. Any other
// is split as MetaAdd splits it, with an empty part refused. Each item is then
// one the field holds, such as the id of a document that is gone, or is read as
// MetaAdd reads it. A blank value with no comma, given to a list field, is
// refused only where the field has a closed set of values.
func (s *Stores) MetaRemove(ctx context.Context, in Input, field string, values ...string) (Written, error) {
	return s.writeField(ctx, in, fieldWrite{op: opRemove, field: field, values: values})
}

type fieldOp string

const (
	opSet    fieldOp = "set"
	opUnset  fieldOp = "unset"
	opAdd    fieldOp = "add"
	opRemove fieldOp = "remove"
)

// fieldWrite is a change to one schema field.
type fieldWrite struct {
	op     fieldOp
	field  string
	values []string
}

func (s *Stores) writeField(ctx context.Context, in Input, w fieldWrite) (Written, error) {
	return s.writeRow(ctx, in, rowWrite{
		action: "meta " + string(w.op),
		detail: w.field,
		prepare: func(ctx context.Context, rd *reading, _ Document, schema docformat.Schema, row docformat.Row) (rowEdit, error) {
			return s.prepareField(ctx, rd, arg(in.Text), w, schema, row)
		},
	})
}

// rowEdit changes row, the metadata of the document d, against one head.
type rowEdit func(ctx context.Context, at site, d placed, row docformat.Row) error

// placed is a document as it is filed at a head.
type placed struct{ id, dir string }

// prepareField checks a field write against the schema and the row as it is now,
// and resolves the documents it names. The caller holds no lock. label names the
// document in a fix.
func (s *Stores) prepareField(ctx context.Context, rd *reading, label gitlock.Arg, w fieldWrite, schema docformat.Schema, row docformat.Row) (rowEdit, error) {
	spec, err := s.writableField(label, w, schema, row)
	if err != nil {
		return nil, err
	}
	switch w.op {
	case opUnset:
		return func(_ context.Context, _ site, _ placed, row docformat.Row) error {
			delete(row, w.field)
			return nil
		}, nil
	case opSet:
		value := docformat.StringValue(w.values[0])
		if err := checkValues(docformat.Schema{spec}, w.field, value, "give a value the field accepts"); err != nil {
			return nil, err
		}
		return func(_ context.Context, _ site, _ placed, row docformat.Row) error {
			row[w.field] = value
			return nil
		}, nil
	case opAdd, opRemove:
	}
	if len(w.values) == 0 {
		return nil, invalidArgument("no value is given to "+string(w.op), "give at least one value")
	}
	items, err := s.fieldItems(ctx, rd, w, spec, row[w.field].Items())
	if err != nil {
		return nil, err
	}
	if w.op == opAdd {
		return addItems(w.field, items), nil
	}
	return func(_ context.Context, _ site, d placed, row docformat.Row) error {
		if err := checkList(d, row, w.field); err != nil {
			return err
		}
		setField(row, w.field, docformat.ListValue(itemsBeyond(row[w.field], docformat.StringListValue(items...))...))
		return nil
	}, nil
}

// fieldItems returns the items that the values of an add or a remove name, as
// the row keeps them. held is the items the field has now.
func (s *Stores) fieldItems(ctx context.Context, rd *reading, w fieldWrite, spec docformat.FieldSpec, held []docformat.Value) ([]string, error) {
	removes := func(item string) bool {
		return w.op == opRemove && slices.ContainsFunc(held, docformat.StringValue(item).Equal)
	}
	var items []string
	for _, value := range w.values {
		// An item committed by hand can hold a comma, or be blank or padded.
		if removes(value) {
			items = append(items, value)
			continue
		}
		parts := strings.Split(value, ",")
		for _, part := range parts {
			item := strings.TrimSpace(part)
			if item == "" && (w.op == opAdd || len(parts) > 1) {
				fix := "leave the empty item out, or check the command that gives it"
				if len(parts) > 1 {
					fix = "leave out the space after the comma or quote the list, and leave out any empty item"
				}
				return nil, CodeInvalidValue.New(fmt.Sprintf("an item given to %s is empty", w.field), fix)
			}
			switch {
			case item != "" && removes(item):
			case spec.Type == docformat.FieldRelation:
				doc, err := s.reference(ctx, rd, Input{Text: item}, acceptLinked)
				if err != nil {
					return nil, err
				}
				item = doc.ID
			default:
				if err := checkValues(docformat.Schema{spec}, w.field, docformat.StringListValue(item), "give items the field accepts"); err != nil {
					return nil, err
				}
			}
			items = append(items, item)
		}
	}
	return items, nil
}

// addItems adds the items that a list field lacks.
func addItems(field string, items []string) rowEdit {
	return func(_ context.Context, _ site, d placed, row docformat.Row) error {
		if err := checkList(d, row, field); err != nil {
			return err
		}
		for _, item := range items {
			held := row[field].Items()
			if value := docformat.StringValue(item); !slices.ContainsFunc(held, value.Equal) {
				row[field] = docformat.ListValue(append(held, value)...)
			}
		}
		return nil
	}
}

// checkList refuses to change a field written outside docstore as something
// other than a list, whose value would be lost.
func checkList(d placed, row docformat.Row, field string) error {
	if isList(row[field]) {
		return nil
	}
	return CodeSchemaInvalid.New(fmt.Sprintf("the field %s of %s holds %s, which is not a list", field, d.id, row[field]),
		"ask the user to correct the document's row file in the store's repository with git")
}

// undeclared returns the fields that row holds a value of and that neither
// docstore nor the schema declares, sorted. An empty list is no value.
func undeclared(row docformat.Row, schema docformat.Schema) []string {
	return slices.DeleteFunc(sortedKeys(row), func(name string) bool {
		switch name {
		case docformat.FieldOrder, docformat.FieldCreated, docformat.FieldChanged, docformat.FieldAliases:
			return true
		}
		_, declared := schema.Lookup(name)
		return declared || sameValue(row[name], docformat.Value{})
	})
}

// writableField returns the declaration of the field to write, which is zero for
// an unset of one that only the row holds, or INVALID_ARGUMENT for one that w
// cannot write.
func (s *Stores) writableField(label gitlock.Arg, w fieldWrite, schema docformat.Schema, row docformat.Row) (docformat.FieldSpec, error) {
	refuse := func(message, fix string) (docformat.FieldSpec, error) {
		return docformat.FieldSpec{}, invalidArgument(message, fix)
	}
	if w.op == opUnset && slices.Contains(undeclared(row, schema), w.field) {
		return docformat.FieldSpec{}, nil
	}
	switch w.field {
	case docformat.FieldOrder:
		return refuse("the order key is not written as a field", command(s.settings.Vocabulary.Order, "order the document", label)+" to change where it is listed")
	case docformat.FieldCreated, docformat.FieldChanged, docformat.FieldAliases,
		"id", "address", "title", "name", "path", "modified", "author":
		return refuse(fmt.Sprintf("the field %s is kept by the store and cannot be written", w.field), "write a field that the store's schema declares")
	}
	spec, ok := schema.Lookup(w.field)
	if !ok {
		names := make([]string, len(schema))
		for i, f := range schema {
			names[i] = f.Name
		}
		return docformat.FieldSpec{}, invalidArgument(fmt.Sprintf("the store's schema declares no field %q", w.field),
			"write a field that the store's schema declares").WithValidValues(names...)
	}
	list := spec.Type == docformat.FieldList || spec.Type == docformat.FieldRelation
	if scalar := w.op == opSet || w.op == opUnset; scalar == list {
		fix := "set or unset it"
		if list {
			fix = "add or remove its items"
		}
		return refuse(fmt.Sprintf("the field %s has type %s, which %s does not change", w.field, spec.Type, w.op), fix)
	}
	return spec, nil
}

// checkValues returns INVALID_VALUE for a value that the schema refuses in the
// field.
func checkValues(schema docformat.Schema, field string, v docformat.Value, fix string) error {
	for _, text := range append(v.Items(), v) {
		if s, ok := text.Text(); ok && !utf8.ValidString(s) {
			return CodeInvalidValue.New(fmt.Sprintf("a value for %s is not valid UTF-8", field), fix)
		}
	}
	violations := docformat.ValidateRow(docformat.Row{field: v}, schema)
	if len(violations) == 0 {
		return nil
	}
	first := violations[0]
	message := fmt.Sprintf("%s does not accept %s", field, first.Value)
	if first.Rule == docformat.RuleForbiddenCharacter {
		// A comma splits a list field's value, so only an alias can hold one here.
		forbidden := "tab or line break"
		if text, _ := first.Value.Text(); strings.Contains(text, ",") {
			forbidden = "comma, tab, or line break"
		}
		message = fmt.Sprintf("an item of %s cannot hold a %s, as %s does", field, forbidden, first.Value)
	}
	err := CodeInvalidValue.New(message, fix)
	if len(first.Accepted) > 0 {
		err = err.WithValidValues(first.Accepted...)
	}
	return err
}

// resolvable reports whether an input of this text is looked up as an alias.
func resolvable(alias string) bool {
	kind := docaddress.Classify(alias)
	return kind == docaddress.KindID || kind == docaddress.KindPath
}

// rowWrite is a change to a document's metadata.
type rowWrite struct {
	// action and detail are the words of the commit message around the address.
	action, detail string
	// prepare checks the change before anything is staged or locked, against the
	// document's metadata as it is now, staged changes included. doc has the id
	// that a checkout minted for an unregistered document.
	prepare func(ctx context.Context, rd *reading, doc Document, schema docformat.Schema, row docformat.Row) (rowEdit, error)
	// reads returns the files at a head whose content the edit reads, beyond the
	// document's own row, so that a hosted store's clone fetches them first. Nil
	// is none.
	reads func(at site, d placed) ([]treeFile, error)
}

// writeRow stages or commits w, as MetaSet says.
func (s *Stores) writeRow(ctx context.Context, in Input, w rowWrite) (Written, error) {
	rd := newReading()
	out, err := s.rowWritten(ctx, rd, in, w)
	out.Notices = rd.notices
	return wrote(out, err)
}

func (s *Stores) rowWritten(ctx context.Context, rd *reading, in Input, w rowWrite) (Written, error) {
	for {
		tgt, err := s.target(ctx, rd, in)
		out := tgt.written()
		if err != nil {
			return out, err
		}
		again := false
		if tgt.live != nil {
			again, err = s.stageWrite(ctx, rd, tgt, w, &out)
		} else {
			err = s.commitWrite(ctx, rd, tgt, w, &out)
		}
		if !again {
			return out, err
		}
	}
}

// stageWrite applies w to what the document's live checkout has staged, at the
// head the record is saved under. A neighbour that moves after that, before
// the checkin, is not looked at again: the staged key is then a value like any
// other. It reports true when that checkout ended or lost its lock meanwhile,
// and the document must be found again.
func (s *Stores) stageWrite(ctx context.Context, rd *reading, tgt target, w rowWrite, out *Written) (again bool, err error) {
	st, live := tgt.doc.Store, *tgt.live
	if live.Base == "" {
		return false, s.errLive(tgt)
	}
	current := func() (*record, error) {
		rec, err := s.claimant(st.Key, claimOf(tgt.doc))
		if rec == nil || rec.name() != live.name() || rec.Token != live.Token {
			again = err == nil
			return nil, err
		}
		return rec, nil
	}
	// atHead reads the head this hold will save under: its tree, the directory
	// of the document's body there, and whether that directory allows a write.
	var at site
	var row docformat.Row
	d := placed{id: live.ID}
	atHead := func(rec *record, head string) error {
		var err error
		if at, err = s.siteAt(ctx, st, head); err != nil {
			return err
		}
		file := rec.Path
		if body, held := at.tree.files(*rec)[bodyKey]; held {
			file = body.path
		}
		d.dir = storeDir(file)
		if _, err = s.writable(at.cfg, file, documentLabel(tgt.doc)); err != nil {
			return err
		}
		return s.rowInPlace(st, at.tree, rec.ID, documentLabel(tgt.doc), "run the command again")
	}
	// held brings the host's head into the clone, and runs read under the
	// repository's lock at it, once a hosted store's clone holds the row at the
	// record's row base and what more reads gives.
	held := func(more func() ([]treeFile, error), read func(rec *record) error) error {
		brought, err := s.bringHead(ctx, rd, st)
		if err != nil {
			return err
		}
		return s.fetching(ctx, nil, func() (l lack, err error) {
			err = s.withStore(ctx, st, func() error {
				rec, err := current()
				if err != nil || again {
					return err
				}
				if err = atHead(rec, brought.head); err != nil {
					return err
				}
				l, err = s.lacking(ctx, st, func() ([]treeFile, error) {
					files, err := s.rowAt(ctx, st, rec.rowBase(), rec.ID)
					if err != nil || more == nil {
						return files, err
					}
					extra, err := more()
					return append(files, extra...), err
				})
				if err != nil || !l.none() {
					return err
				}
				return read(rec)
			})
			return l, err
		})
	}
	err = held(nil, func(rec *record) (err error) {
		_, row, err = s.stagedRows(ctx, st, *rec)
		return err
	})
	if err != nil || again {
		return again, err
	}
	doc := tgt.doc
	doc.ID = live.ID
	// prepare stays outside the lock. The schema is the first head's, an early
	// check; the checkin validates the row at the head it commits.
	schema := at.cfg.Schema
	edit, err := w.prepare(ctx, rd, doc, schema, row)
	if err != nil {
		return false, err
	}
	var reads func() ([]treeFile, error)
	if w.reads != nil {
		reads = func() ([]treeFile, error) { return w.reads(at, d) }
	}
	err = held(reads, func(rec *record) error {
		base, row, err := s.stagedRows(ctx, st, *rec)
		if err != nil {
			return err
		}
		next := maps.Clone(row)
		if err := edit(ctx, at, d, next); err != nil {
			return err
		}
		out.ID, out.Live, out.Outcome = rec.ID, s.live(st, *rec), WriteUnchanged
		if len(changedFields(row, next)) == 0 {
			return nil
		}
		staged := *rec
		if err := stageRow(&staged, rec.rowBase(), base, next); err != nil {
			return err
		}
		if err := s.save(s.checkout(tgt.reg, st, *rec), func(r *record) {
			r.stagedState = staged.stagedState
		}); err != nil {
			return err
		}
		out.Outcome = WriteStaged
		return nil
	})
	return again, err
}

// errLive refuses a write that a live checkout is in the way of.
func (s *Stores) errLive(tgt target) error {
	return s.errCheckedOut(documentLabel(tgt.doc)+" has a checkout on this machine", *s.live(tgt.doc.Store, *tgt.live))
}

// commitWrite commits w to a document with no live checkout. The metadata that
// w is prepared against is read at the host's head.
func (s *Stores) commitWrite(ctx context.Context, rd *reading, tgt target, w rowWrite, out *Written) error {
	doc := tgt.doc
	st, label := doc.Store, documentLabel(doc)
	if tgt.isNew || doc.ID == "" {
		return s.errUnregistered(ctx, doc, tgt.isNew)
	}
	// reads is the document's row at a head, with what the edit reads there.
	reads := func(at site) ([]treeFile, error) {
		files, err := at.tree.row(doc.ID)
		body, held := at.tree.document(at.cfg.Kind.Extension, doc.ID, doc.Path)
		if err != nil || !held || w.reads == nil {
			return files, err
		}
		more, err := w.reads(at, placed{id: doc.ID, dir: storeDir(body.path)})
		return append(files, more...), err
	}
	brought, err := s.bringHead(ctx, rd, st)
	if err != nil {
		return err
	}
	var schema docformat.Schema
	var base docformat.Row
	err = s.readSite(ctx, st, brought.head, reads, func(at site) (err error) {
		if _, err := s.writable(at.cfg, doc.Path, label); err != nil {
			return err
		}
		if err := s.rowInPlace(st, at.tree, doc.ID, label, "run the command again"); err != nil {
			return err
		}
		schema = at.cfg.Schema
		base, err = s.readRow(ctx, st, at.tree, doc.ID)
		return err
	})
	if err != nil {
		return err
	}
	edit, err := w.prepare(ctx, rd, doc, schema, base)
	if err != nil {
		return err
	}
	plan := func(ctx context.Context, at site) (writePlan, error) {
		body, held := at.tree.document(at.cfg.Kind.Extension, doc.ID, doc.Path)
		if !held {
			return writePlan{}, s.errGone(label)
		}
		policy, err := s.writable(at.cfg, body.path, label)
		if err != nil {
			return writePlan{}, err
		}
		if err := s.rowInPlace(st, at.tree, doc.ID, label, "run the command again"); err != nil {
			return writePlan{}, err
		}
		head, err := s.readRow(ctx, st, at.tree, doc.ID)
		if err != nil {
			return writePlan{}, err
		}
		// The edit is made to the head's row, not to the one first read, so that
		// a write with nothing to change is one the head already holds.
		next := maps.Clone(head)
		if err := edit(ctx, at, placed{id: doc.ID, dir: storeDir(body.path)}, next); err != nil {
			return writePlan{}, err
		}
		if conflicts := overwritten(base, head, next); len(conflicts) > 0 {
			return writePlan{}, errRowConflict(label, "run the command again, which applies it to the new head", conflicts)
		}
		if len(changedFields(head, next)) == 0 {
			return writePlan{}, nil
		}
		write, err := s.oneShotRow(doc.ID, label, next, at.cfg.Schema)
		if err != nil {
			return writePlan{}, err
		}
		return writePlan{
			changes: []change{write}, exclusive: policy == docformat.PolicyExclusive,
			message: strings.TrimSpace(w.action + " " + portable(st, body.path) + " " + w.detail),
		}, nil
	}
	return s.oneShot(ctx, rd, tgt, shotPlan{reads: reads, plan: plan}, out)
}

// oneShotRow is rowChange for a row that a one-shot write changed.
func (s *Stores) oneShotRow(id, label string, row docformat.Row, schema docformat.Schema) (change, error) {
	touch(row, s.now())
	v := s.settings.Vocabulary
	return rowChange(id, row, schema, command(v.Checkout, "check out "+label, arg(label))+", correct each field there ("+
		command(v.MetaSet, "set it again", arg(label), choice("<field>"), choice("<value>"))+"), and "+command(v.Checkin, "check it in", choice("<path>")))
}

func (s *Stores) errGone(label string) error {
	return CodeDeletedAtHead.New(fmt.Sprintf("%s was deleted by another writer", label),
		command(s.settings.Vocabulary.Get, "read "+label, arg(label))+" to confirm it is gone before running the command again")
}

// FieldValue is one initial value of a new document's metadata: the whole value
// of a text or enum field, commas included, or items of a list or relation field,
// separated by commas as MetaAdd takes them.
type FieldValue struct{ Field, Value string }

// initialRow checks the metadata given to a new document of st against the
// schema at head, and returns it staged, with no row base. It writes nothing.
func (s *Stores) initialRow(ctx context.Context, st Store, head string, fields []FieldValue) (stagedState, error) {
	if len(fields) == 0 {
		return stagedState{}, nil
	}
	var at site
	err := s.withStore(ctx, st, func() (err error) {
		at, err = s.siteAt(ctx, st, head)
		return err
	})
	if err != nil {
		return stagedState{}, err
	}
	row := docformat.Row{}
	for i, f := range fields {
		w := fieldWrite{op: opAdd, field: f.Field, values: []string{f.Value}}
		if spec, _ := at.cfg.Schema.Lookup(f.Field); spec.Type == docformat.FieldText || spec.Type == docformat.FieldEnum {
			w.op = opSet
			if slices.ContainsFunc(fields[:i], func(earlier FieldValue) bool { return earlier.Field == f.Field }) {
				return stagedState{}, invalidArgument(fmt.Sprintf("%s holds one value and is given more than once", f.Field), "give it once")
			}
		}
		edit, err := s.prepareField(ctx, nil, choice("<id>"), w, at.cfg.Schema, row)
		if err != nil {
			return stagedState{}, err
		}
		if err := edit(ctx, at, placed{}, row); err != nil {
			return stagedState{}, err
		}
	}
	var rec record
	if err := stageRow(&rec, point{}, docformat.Row{}, row); err != nil {
		return stagedState{}, err
	}
	return rec.stagedState, nil
}
