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

type registryEntry struct {
	Name    string
	Alias   string
	Backend string
	Repo    *registryRepo
}

type registryRepo struct {
	Host  string
	Owner string
	Name  string
	// ID is optional, as an entry written at state version 2 has none.
	ID string
}

func decodeRegistryFile(path string, src []byte) (map[string]registryEntry, error) {
	f, err := parser.ParseFile(path, src)
	if err != nil {
		return nil, err
	}
	top, err := readFields("the file", f.Decls)
	if err != nil {
		return nil, err
	}
	stores, err := top.structure("stores")
	if err != nil {
		return nil, err
	}
	entries := make(map[string]registryEntry, len(stores.values))
	for _, key := range slices.Sorted(maps.Keys(stores.values)) {
		fields, err := stores.structure(key)
		if err != nil {
			return nil, err
		}
		var e registryEntry
		err = cmp.Or(
			fields.text("name", &e.Name),
			fields.text("backend", &e.Backend),
		)
		if fields.has("alias") {
			err = cmp.Or(err, fields.text("alias", &e.Alias))
		}
		if fields.has("repo") {
			repo, repoErr := fields.structure("repo")
			if repoErr != nil {
				return nil, repoErr
			}
			e.Repo = &registryRepo{}
			err = cmp.Or(err,
				repo.text("host", &e.Repo.Host),
				repo.text("owner", &e.Repo.Owner),
				repo.text("name", &e.Repo.Name),
			)
			if repo.has("id") {
				err = cmp.Or(err, repo.text("id", &e.Repo.ID))
			}
			err = cmp.Or(err, repo.unknown())
		}
		if err := cmp.Or(err, fields.unknown()); err != nil {
			return nil, err
		}
		entries[key] = e
	}
	return entries, top.unknown()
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

func (c cueFields) unknown() error {
	if len(c.values) == 0 {
		return nil
	}
	return fmt.Errorf("%s has the unknown field %s", c.at, slices.Sorted(maps.Keys(c.values))[0])
}

// encodeRegistryFile writes the entries in the order of keys.
func encodeRegistryFile(keys []string, entries map[string]registryEntry) ([]byte, error) {
	field := func(name string, value ast.Expr) ast.Decl {
		return &ast.Field{Label: ast.NewIdent(name), Value: value}
	}
	stores := &ast.StructLit{}
	for _, key := range keys {
		e := entries[key]
		entry := &ast.StructLit{Elts: []ast.Decl{field("name", ast.NewString(e.Name))}}
		if e.Alias != "" {
			entry.Elts = append(entry.Elts, field("alias", ast.NewString(e.Alias)))
		}
		entry.Elts = append(entry.Elts, field("backend", ast.NewString(e.Backend)))
		if e.Repo != nil {
			repo := &ast.StructLit{Elts: []ast.Decl{
				field("host", ast.NewString(e.Repo.Host)),
				field("owner", ast.NewString(e.Repo.Owner)),
				field("name", ast.NewString(e.Repo.Name)),
			}}
			if e.Repo.ID != "" {
				repo.Elts = append(repo.Elts, field("id", ast.NewString(e.Repo.ID)))
			}
			entry.Elts = append(entry.Elts, field("repo", repo))
		}
		stores.Elts = append(stores.Elts, &ast.Field{Label: ast.NewString(key), Value: entry})
	}
	return format.Node(&ast.File{Decls: []ast.Decl{field("stores", stores)}})
}
