package docstore

import (
	"cmp"
	"fmt"
	"maps"
	"slices"

	"cuelang.org/go/cue/ast"
	"cuelang.org/go/cue/format"
	"cuelang.org/go/cue/literal"
	"cuelang.org/go/cue/parser"
	"cuelang.org/go/cue/token"
)

// The registry file is CUE data, like config.cue: structs and strings, with
// nothing to evaluate. Its decoder is closed, so an entry this version does not
// understand is refused rather than dropped at the next write.

type registryRepository struct {
	Key     string
	Backend string
	// Repo is nil for a local repository.
	Repo   *registryRepo
	Stores []registryStore
}

type registryRepo struct {
	Host  string
	Owner string
	Name  string
	// ID is optional, as a user who restores an entry may not know it.
	ID string
}

type registryStore struct {
	Key       string
	Name      string
	Alias     string
	Directory string
	Settings  registrySettings
}

// registrySettings is the settings saved for a store. A nil or empty field is not
// set.
type registrySettings struct {
	ReadOnly                         *bool
	SyncTTL, AuthorName, AuthorEmail string
}

// decodeRegistryFile returns the repositories, and the stores of each, by key.
func decodeRegistryFile(path string, src []byte) ([]registryRepository, error) {
	f, err := parser.ParseFile(path, src)
	if err != nil {
		return nil, err
	}
	top, err := readFields("the file", f.Decls)
	if err != nil {
		return nil, err
	}
	repos, err := each(top, "repositories", decodeRepository)
	return repos, cmp.Or(err, top.unknown())
}

// each decodes every struct in the struct name of c, in the order of their keys.
func each[T any](c cueFields, name string, decode func(key string, fields cueFields) (T, error)) ([]T, error) {
	entries, err := c.structure(name)
	if err != nil {
		return nil, err
	}
	var out []T
	for _, key := range slices.Sorted(maps.Keys(entries.values)) {
		fields, err := entries.structure(key)
		if err != nil {
			return nil, err
		}
		entry, err := decode(key, fields)
		if err := cmp.Or(err, fields.unknown()); err != nil {
			return nil, err
		}
		out = append(out, entry)
	}
	return out, nil
}

func decodeRepository(key string, fields cueFields) (registryRepository, error) {
	r := registryRepository{Key: key}
	err := fields.text("backend", &r.Backend)
	if fields.has("repo") {
		repo, repoErr := fields.structure("repo")
		if repoErr != nil {
			return r, repoErr
		}
		r.Repo = &registryRepo{}
		err = cmp.Or(err,
			repo.text("host", &r.Repo.Host),
			repo.text("owner", &r.Repo.Owner),
			repo.text("name", &r.Repo.Name),
			repo.optional("id", &r.Repo.ID),
			repo.unknown(),
		)
	}
	if err != nil {
		return r, err
	}
	r.Stores, err = each(fields, "stores", decodeStore)
	return r, err
}

func decodeStore(key string, fields cueFields) (registryStore, error) {
	st := registryStore{Key: key}
	err := cmp.Or(
		fields.text("name", &st.Name),
		fields.optional("alias", &st.Alias),
		fields.text("directory", &st.Directory),
	)
	if err != nil || !fields.has("settings") {
		return st, err
	}
	set, err := fields.structure("settings")
	if err != nil {
		return st, err
	}
	if set.has("readonly") {
		st.Settings.ReadOnly = new(bool)
		err = set.boolean("readonly", st.Settings.ReadOnly)
	}
	err = cmp.Or(err, set.optional("sync_ttl", &st.Settings.SyncTTL))
	if err != nil || !set.has("author") {
		return st, cmp.Or(err, set.unknown())
	}
	author, err := set.structure("author")
	if err != nil {
		return st, err
	}
	return st, cmp.Or(
		author.optional("name", &st.Settings.AuthorName),
		author.optional("email", &st.Settings.AuthorEmail),
		author.unknown(),
		set.unknown(),
	)
}

// cueFields is the fields of one struct. Reading a field takes it out, so what
// is left is unknown.
type cueFields struct {
	at     string
	values map[string]ast.Expr
}

func readFields(at string, decls []ast.Decl) (cueFields, error) {
	fields := cueFields{at: at, values: map[string]ast.Expr{}}
	for _, d := range decls {
		if _, ok := d.(*ast.CommentGroup); ok {
			continue
		}
		f, ok := d.(*ast.Field)
		if !ok || f.Constraint != token.ILLEGAL || f.Alias != nil || len(f.Attrs) > 0 {
			return cueFields{}, fmt.Errorf("%s holds something other than plain fields", at)
		}
		name, _, err := ast.LabelName(f.Label)
		if err != nil {
			return cueFields{}, fmt.Errorf("%s has a field label that is not a name", at)
		}
		if fields.has(name) {
			return cueFields{}, fmt.Errorf("%s declares %s more than once", at, name)
		}
		fields.values[name] = f.Value
	}
	return fields, nil
}

func (c cueFields) has(name string) bool { return c.values[name] != nil }

func (c cueFields) take(name string) (ast.Expr, error) {
	v := c.values[name]
	if v == nil {
		return nil, fmt.Errorf("%s has no %s", c.at, name)
	}
	delete(c.values, name)
	return v, nil
}

func (c cueFields) structure(name string) (cueFields, error) {
	v, err := c.take(name)
	if err != nil {
		return cueFields{}, err
	}
	s, ok := v.(*ast.StructLit)
	if !ok {
		return cueFields{}, fmt.Errorf("%s in %s is not a struct", name, c.at)
	}
	return readFields(name, s.Elts)
}

func (c cueFields) text(name string, dst *string) error {
	v, err := c.take(name)
	if err != nil {
		return err
	}
	lit, ok := v.(*ast.BasicLit)
	if ok && lit.Kind == token.STRING {
		*dst, err = literal.Unquote(lit.Value)
	}
	if !ok || lit.Kind != token.STRING || err != nil {
		return fmt.Errorf("%s in %s is not a string", name, c.at)
	}
	return nil
}

// optional is text for a field that may be missing, but not empty, which would be
// dropped at the next write.
func (c cueFields) optional(name string, dst *string) error {
	if !c.has(name) {
		return nil
	}
	err := c.text(name, dst)
	if err == nil && *dst == "" {
		err = fmt.Errorf("%s in %s is empty", name, c.at)
	}
	return err
}

func (c cueFields) boolean(name string, dst *bool) error {
	v, err := c.take(name)
	if err != nil {
		return err
	}
	lit, ok := v.(*ast.BasicLit)
	if !ok || (lit.Kind != token.TRUE && lit.Kind != token.FALSE) {
		return fmt.Errorf("%s in %s is not true or false", name, c.at)
	}
	*dst = lit.Kind == token.TRUE
	return nil
}

func (c cueFields) unknown() error {
	if len(c.values) == 0 {
		return nil
	}
	return fmt.Errorf("%s has the unknown field %s", c.at, slices.Sorted(maps.Keys(c.values))[0])
}

// encodeRegistryFile writes the entries in their order.
func encodeRegistryFile(entries []registryRepository) ([]byte, error) {
	repos := &ast.StructLit{}
	for _, r := range entries {
		entry := &ast.StructLit{Elts: []ast.Decl{cueField("backend", ast.NewString(r.Backend))}}
		if r.Repo != nil {
			entry.Elts = append(entry.Elts, cueField("repo", texts("host", r.Repo.Host, "owner", r.Repo.Owner, "name", r.Repo.Name, "id", r.Repo.ID)))
		}
		stores := &ast.StructLit{}
		for _, st := range r.Stores {
			stores.Elts = append(stores.Elts, &ast.Field{Label: ast.NewString(st.Key), Value: encodeStore(st)})
		}
		entry.Elts = append(entry.Elts, cueField("stores", stores))
		repos.Elts = append(repos.Elts, &ast.Field{Label: ast.NewString(r.Key), Value: entry})
	}
	return format.Node(&ast.File{Decls: []ast.Decl{cueField("repositories", repos)}})
}

func encodeStore(st registryStore) *ast.StructLit {
	entry := texts("name", st.Name, "alias", st.Alias, "directory", st.Directory)
	set := &ast.StructLit{}
	if st.Settings.ReadOnly != nil {
		set.Elts = append(set.Elts, cueField("readonly", ast.NewBool(*st.Settings.ReadOnly)))
	}
	set.Elts = append(set.Elts, texts("sync_ttl", st.Settings.SyncTTL).Elts...)
	if author := texts("name", st.Settings.AuthorName, "email", st.Settings.AuthorEmail); len(author.Elts) > 0 {
		set.Elts = append(set.Elts, cueField("author", author))
	}
	if len(set.Elts) > 0 {
		entry.Elts = append(entry.Elts, cueField("settings", set))
	}
	return entry
}

func cueField(name string, value ast.Expr) ast.Decl {
	return &ast.Field{Label: ast.NewIdent(name), Value: value}
}

// texts is a struct of the names and values in pairs, without those whose value
// is empty.
func texts(pairs ...string) *ast.StructLit {
	out := &ast.StructLit{}
	for i := 0; i+1 < len(pairs); i += 2 {
		if pairs[i+1] != "" {
			out.Elts = append(out.Elts, cueField(pairs[i], ast.NewString(pairs[i+1])))
		}
	}
	return out
}
