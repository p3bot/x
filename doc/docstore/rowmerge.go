package docstore

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/doc/docformat"
)

// FieldConflict is a metadata field that the head and a write each gave another
// value. A zero Value is a field that a side does not hold.
type FieldConflict struct {
	Field        string
	Head, Staged docformat.Value
}

// mergeRows applies to head what mine changed since base. A conflicting field is
// returned, and holds mine's value in the merged row. created and changed are
// the store's own, so they are never compared and stay as head has them.
func mergeRows(base, head, mine docformat.Row) (merged docformat.Row, conflicts []FieldConflict) {
	merged = docformat.Row{}
	maps.Copy(merged, head)
	for _, name := range changedFields(base, mine) {
		was, theirs, ours := base[name], head[name], mine[name]
		switch {
		case sameValue(theirs, ours):
		case isList(was) && isList(theirs) && isList(ours):
			setField(merged, name, mergeLists(was, theirs, ours))
		case sameValue(was, theirs):
			setField(merged, name, ours)
		default:
			conflicts = append(conflicts, FieldConflict{Field: name, Head: theirs, Staged: ours})
			setField(merged, name, ours)
		}
	}
	return merged, conflicts
}

// overwritten returns the fields that next, an edit of head, gives another value
// although head no longer holds what base did. A list is not one of them, as an
// edit of a list only adds or removes items.
func overwritten(base, head, next docformat.Row) []FieldConflict {
	var conflicts []FieldConflict
	for _, name := range changedFields(head, next) {
		was, theirs, ours := base[name], head[name], next[name]
		// No value counts as a list, so all three are asked.
		if (isList(was) && isList(theirs) && isList(ours)) || sameValue(was, theirs) {
			continue
		}
		conflicts = append(conflicts, FieldConflict{Field: name, Head: theirs, Staged: ours})
	}
	return conflicts
}

// changedFields returns the fields that row holds another value of than base,
// sorted.
func changedFields(base, row docformat.Row) []string {
	names := map[string]bool{}
	for _, side := range []docformat.Row{base, row} {
		for name := range side {
			if name != docformat.FieldCreated && name != docformat.FieldChanged && !sameValue(base[name], row[name]) {
				names[name] = true
			}
		}
	}
	return sortedKeys(names)
}

// sameValue compares two lists by their items alone, whatever the order. A list
// with no items is the same as no field, which is what it is written as.
func sameValue(a, b docformat.Value) bool {
	if !isList(a) || !isList(b) {
		return a.Equal(b)
	}
	return len(itemsBeyond(a, b)) == 0 && len(itemsBeyond(b, a)) == 0
}

func isList(v docformat.Value) bool { return v.Kind() == docformat.KindList || v.Kind() == 0 }

// itemsBeyond returns the items of a that b lacks.
func itemsBeyond(a, b docformat.Value) []docformat.Value {
	held := b.Items()
	return slices.DeleteFunc(a.Items(), func(item docformat.Value) bool { return slices.ContainsFunc(held, item.Equal) })
}

func mergeLists(was, theirs, ours docformat.Value) docformat.Value {
	removed := docformat.ListValue(itemsBeyond(was, ours)...)
	kept := docformat.ListValue(itemsBeyond(theirs, removed)...)
	added := itemsBeyond(docformat.ListValue(itemsBeyond(ours, was)...), kept)
	return docformat.ListValue(append(kept.Items(), added...)...)
}

// setField sets a field, or removes it when v is nothing or an empty list.
func setField(row docformat.Row, name string, v docformat.Value) {
	if isList(v) && len(v.Items()) == 0 {
		delete(row, name)
		return
	}
	row[name] = v
}

// readRow returns the row of document id in the tree, empty when it has none. A
// row that does not decode is SCHEMA_INVALID, with the *docformat.DecodeError as
// its cause.
func (s *Stores) readRow(ctx context.Context, st Store, t tree, id string) (docformat.Row, error) {
	if id == "" {
		return docformat.Row{}, nil
	}
	file, err := docformat.RowPath(id)
	if err != nil {
		return nil, fmt.Errorf("docstore: %w", err)
	}
	f, ok := t[file]
	if !ok {
		return docformat.Row{}, nil
	}
	contents, err := s.repo(st).contents(ctx, fileSet{bodyKey: f})
	if err != nil {
		return nil, err
	}
	row, err := docformat.DecodeRow(contents[bodyKey])
	if err != nil {
		return nil, CodeSchemaInvalid.New(fmt.Sprintf("the committed metadata of %s in store %s cannot be read: %v", id, st.AddressName, err),
			"ask the user to correct "+shown(f.rooted())+" in the store's repository with git").WithCause(err)
	}
	return row, nil
}

// stagedRows returns the row that a checkout's staged row was made from, and the
// row as it is staged. With nothing staged the two are equal.
func (s *Stores) stagedRows(ctx context.Context, st Store, rec record) (base, staged docformat.Row, err error) {
	t, err := s.repo(st).tree(ctx, rec.rowBase())
	if err != nil {
		return nil, nil, err
	}
	if base, err = s.readRow(ctx, st, t, rec.ID); err != nil || rec.StagedRow == "" {
		return base, base, err
	}
	if staged, err = docformat.DecodeRow([]byte(rec.StagedRow)); err != nil {
		return nil, nil, fmt.Errorf("docstore: the row staged for %s is not valid: %w", rec.ID, err)
	}
	return base, staged, nil
}

// stageRow makes row the staged row of rec, on the row base at a commit. A row
// that changes no field of base leaves nothing staged.
func stageRow(rec *record, at point, base, row docformat.Row) error {
	rec.stagedState = stagedState{RowBase: at.commit, RowBaseDir: at.dir}
	changed := changedFields(base, row)
	if len(changed) == 0 {
		return nil
	}
	staged := docformat.Row{}
	maps.Copy(staged, base)
	for _, name := range changed {
		setField(staged, name, row[name])
	}
	// The schema only orders the fields, and this row is never read by its order.
	b, err := docformat.EncodeRow(staged, nil)
	if err != nil {
		return fmt.Errorf("docstore: %w", err)
	}
	rec.StagedRow, rec.StagedFields = string(b), changed
	return nil
}

// rebaseRow moves rec's row base to a commit, and its staged row, which changed
// base into row, onto the row there. A field that also changed there keeps the
// staged value and is returned. While the row there cannot be read, the staged
// row stays on its old base, so that no change is lost or goes unseen.
func (s *Stores) rebaseRow(ctx context.Context, st Store, rec *record, at point, base, row docformat.Row) ([]FieldConflict, error) {
	t, err := s.repo(st).tree(ctx, at)
	if err != nil {
		return nil, err
	}
	head, err := s.readRow(ctx, st, t, rec.ID)
	if _, unreadable := errors.AsType[*docformat.DecodeError](err); unreadable {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	merged, conflicts := mergeRows(base, head, row)
	return conflicts, stageRow(rec, at, head, merged)
}

// conflictDetails lists row conflicts as an error's details: every field, then
// each one with both values.
func conflictDetails(conflicts []FieldConflict) [][2]string {
	if len(conflicts) == 0 {
		return nil
	}
	value := func(v docformat.Value) string {
		if v.Kind() == 0 {
			return "none"
		}
		return v.String()
	}
	details := [][2]string{{"fields", strings.Join(conflictFields(conflicts), ",")}}
	for _, c := range conflicts {
		details = append(details, [2]string{c.Field, "head " + value(c.Head) + ", staged " + value(c.Staged)})
	}
	return details
}

func conflictFields(conflicts []FieldConflict) []string {
	names := make([]string, len(conflicts))
	for i, c := range conflicts {
		names[i] = c.Field
	}
	return names
}

func errRowConflict(label, fix string, conflicts []FieldConflict) *fault.Error {
	return CodeRowConflict.New(
		fmt.Sprintf("the head gave other values to metadata of %s that this write changes, so nothing was committed: %s",
			label, strings.Join(conflictFields(conflicts), ", ")), fix).WithDetails(conflictDetails(conflicts)...)
}

// touch records that row was written at now.
func touch(row docformat.Row, now time.Time) {
	row[docformat.FieldChanged] = docformat.StringValue(now.Format(time.RFC3339))
}

// rowAt returns the row of the document with id at a commit, or none when it has
// no id or no row there.
func (s *Stores) rowAt(ctx context.Context, st Store, at point, id string) ([]treeFile, error) {
	if id == "" || at == (point{}) {
		return nil, nil
	}
	t, err := s.repo(st).tree(ctx, at)
	if err != nil {
		return nil, err
	}
	return t.row(id)
}

// row returns the row of the document with id, or none when it has none.
func (t tree) row(id string) ([]treeFile, error) {
	file, err := docformat.RowPath(id)
	if err != nil {
		return nil, fmt.Errorf("docstore: %w", err)
	}
	if f, ok := t[file]; ok {
		return []treeFile{f}, nil
	}
	return nil, nil
}
