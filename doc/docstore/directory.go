package docstore

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/doc/docformat"
)

// point is a commit of a repository with the directory that a store has there. A
// store can be moved with git, so whatever remembers a commit of a store remembers
// this, and the head of a branch alone is read by the directory in the store's
// entry. The zero point is no commit.
type point struct{ commit, dir string }

// at is the store at head, a head of its repository's branch.
func (s Store) at(head string) point { return point{commit: head, dir: s.Directory} }

// path is the path of the store's file p from the top of the repository.
func (at point) path(p string) string { return at.dir + "/" + p }

// configPath is the path of the store's config.cue from the top of the repository,
// as its entry says.
func (s Store) configPath() string { return s.at("").path(docformat.ConfigFile) }

// where names the repository of a store in a message.
func (s *Stores) where(st Store) string {
	if st.hosted() {
		return st.Repo.String()
	}
	return "its repository at " + s.layout.repoDir(st.repoKey)
}

// pathspec matches exactly the path p from the top of the repository, whose directory can
// have any name that git can hold.
func pathspec(p string) string { return ":(top,literal)" + p }

// checkDirectory refuses a name that a registry entry or a checkout's record
// cannot hold as a directory at the root of a repository.
func checkDirectory(name string) error {
	if name == "" || name == "." || name == ".." || strings.Contains(name, "/") || !utf8.ValidString(name) {
		return fmt.Errorf("%q is not the name of a directory", name)
	}
	return nil
}

// The most that a filename can hold on Linux, in bytes. Windows and macOS count
// longer units, so what fits here fits there.
const directoryNameMax = 255

// checkNewDirectory refuses, for a store to create, a directory that is not one
// path element, or that a checkout of the repository could not hold on Linux,
// macOS, or Windows.
func checkNewDirectory(name string) error {
	refuse := func(why string) error {
		return invalidArgument(fmt.Sprintf("the store's directory %s %s", shown(name), why),
			"name one directory at the root of the repository, such as docs, that Linux, macOS, and Windows can all hold")
	}
	// Windows drops a dot or a space at the end of a name, and reads the part before
	// the first dot as a device.
	device, _, _ := strings.Cut(name, ".")
	device = strings.ToUpper(strings.TrimRight(device, " "))
	switch {
	case name == "":
		return invalidArgument("no directory is given for the store", "name the directory that the store is to have at the root of the repository, such as docs")
	case checkDirectory(name) != nil, strings.ContainsAny(name, `<>:"\|?*`):
		return refuse("is not the name of one directory that every system can hold")
	case strings.ContainsFunc(name, func(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) }):
		return refuse("holds a character that cannot be seen")
	case strings.HasSuffix(name, ".") || strings.HasSuffix(name, " "):
		return refuse("ends with a dot or a space, which Windows drops")
	case len(name) > directoryNameMax:
		return refuse(fmt.Sprintf("is longer than %d bytes", directoryNameMax))
	// Git refuses each of these in a checkout, as git~1 is the short name of .git.
	case strings.EqualFold(name, ".git"), strings.EqualFold(name, "git~1"):
		return refuse("is one that git keeps for itself")
	case isDevice(device):
		return refuse("is the name of a device on Windows")
	}
	return nil
}

func isDevice(name string) bool {
	switch name {
	case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$":
		return true
	}
	for _, port := range []string{"COM", "LPT"} {
		if n, ok := strings.CutPrefix(name, port); ok && utf8.RuneCountInString(n) == 1 && strings.ContainsAny(n, "123456789¹²³") {
			return true
		}
	}
	return false
}

// declaredOther returns the name of the store that a config.cue declares, when that
// is another than name, and otherwise "". One whose name cannot be read may be the
// config of the store with the name.
func declaredOther(src []byte, name string) string {
	if id, err := docformat.DecodeIdentity(src); err == nil && id.Name != name {
		return id.Name
	}
	return ""
}

// errNotHeld is the error of a store whose directory at a commit does not hold it:
// it has no config.cue, or with other, that of the store other. Nothing there is
// served or changed under the store's name.
func (s *Stores) errNotHeld(ctx context.Context, st Store, at point, other string) error {
	if reg, err := s.readRegistry(); err == nil && reg.has(st.Key) && reg.byKey(st.Key).Directory != st.Directory {
		return fault.CodeConflict.New(
			fmt.Sprintf("the directory of store %s was corrected while the command ran", st.AddressName), "run the command again")
	}
	why := "it has no config.cue there"
	if other != "" {
		why = "the config.cue there is that of store " + other
	}
	message := fmt.Sprintf("store %s is not in its directory %s of %s: %s", st.AddressName, shown(at.dir), s.where(st), why)
	if st.hosted() {
		return CodeStoreConfigMissing.New(message,
			s.settings.Vocabulary.registerFix(st.Repo)+" again, which finds the store where it is now")
	}
	from := ""
	if other == "" {
		last, err := s.repo(st).lastConfigCommit(ctx, at)
		if err != nil {
			return fmt.Errorf("find the last config.cue of store %s: %w", st.AddressName, err)
		}
		from = lastHeld(last)
	}
	return CodeStoreConfigMissing.New(message,
		"ask the user to restore the store at "+shown(at.path(docformat.ConfigFile))+" "+s.byGit(st)+from)
}

// lastHeld names the last commit that held a config.cue, or nothing for none.
func lastHeld(commit string) string {
	if commit == "" {
		return ""
	}
	return ", from commit " + commit + ", the last that held it"
}

// notHeld reports whether err is that of a store that its directory does not hold.
func notHeld(err error) bool { return hasCode(err, CodeStoreConfigMissing) }

// rootConfig is a config.cue in a directory at the root of a repository.
type rootConfig struct {
	dir string
	docformat.Identity
	// kind is the kind that it declares, or the zero kind when it cannot be read.
	kind docformat.StoreKind
	// cfg is the config of a store, or the zero Config when err says why it cannot be
	// one.
	cfg docformat.Config
	err error
	// unparsed reports that the file is not CUE, so that it cannot be told whether it
	// is a store's.
	unparsed bool
}

// mayBeStore reports whether the directory holds a store, or may hold a broken one.
// Any other is of another program, and is passed over.
func (c rootConfig) mayBeStore() bool { return c.Store || c.unparsed }

// holds reports whether the directory holds the store with the name.
func (c rootConfig) holds(name string) bool { return c.Name == "" || c.Name == name }

func readRootConfig(dir string, src []byte) rootConfig {
	c := rootConfig{dir: dir}
	var err error
	if c.Identity, err = docformat.DecodeIdentity(src); err != nil {
		c.unparsed = true
	}
	c.cfg, c.err = docformat.DecodeConfig(src)
	// Read apart, as a store is served by its kind when the rest is not valid.
	c.kind, _ = docformat.DecodeKind(src)
	return c
}

// rootConfigs is every config.cue in a directory at the root of a repository, by
// directory.
type rootConfigs []rootConfig

// in returns the config.cue in dir.
func (cs rootConfigs) in(dir string) (rootConfig, bool) {
	for _, c := range cs {
		if c.dir == dir {
			return c, true
		}
	}
	return rootConfig{}, false
}

// hold reports whether the recorded directory of st, a store of the repository,
// holds it.
func (cs rootConfigs) hold(st Store) bool {
	c, ok := cs.in(st.Directory)
	return ok && c.holds(st.Name)
}

// named returns the directories of the stores, broken ones included, that declare
// the name.
func (cs rootConfigs) named(name string) []string {
	var dirs []string
	for _, c := range cs {
		if c.Store && c.Name == name {
			dirs = append(dirs, c.dir)
		}
	}
	return dirs
}

// rootConfigFiles returns the config.cue files in the directories at the root of
// commit, each a regular file. It reads trees alone, which a blobless clone has.
func (r repo) rootConfigFiles(ctx context.Context, commit string) ([]treeFile, error) {
	root, err := r.rootEntries(ctx, commit)
	if err != nil {
		return nil, err
	}
	var dirs, ids []string
	for _, e := range root {
		if e.mode == treeMode {
			dirs, ids = append(dirs, e.path), append(ids, e.blob)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	trees, err := r.objects(ctx, ids)
	if err != nil {
		return nil, err
	}
	var files []treeFile
	for i, t := range trees {
		mode, id, err := treeEntry(t.Body, len(ids[i])/2, docformat.ConfigFile)
		if t.Kind != "tree" {
			err = errors.New("it is not a tree")
		}
		if err != nil {
			return nil, r.unreadable(fmt.Errorf("tree %s: %w", ids[i], err))
		}
		if isRegular(mode) {
			files = append(files, treeFile{dir: dirs[i], path: docformat.ConfigFile, mode: mode, blob: id})
		}
	}
	return files, nil
}

const treeMode = "040000"

// rootEntries returns the entries at the root of commit, directories included, with
// no directory of their own.
func (r repo) rootEntries(ctx context.Context, commit string) ([]treeFile, error) {
	out, err := r.read(ctx, nil, "ls-tree", "-z", "--full-tree", commit)
	if err != nil {
		return nil, err
	}
	return r.parseTree(out, "")
}

// treeEntry finds the entry called name in the body of a tree object, whose object
// ids have the size in bytes, and returns "" for both when there is none.
func treeEntry(body []byte, size int, name string) (mode, id string, err error) {
	for len(body) > 0 {
		head, rest, ok := bytes.Cut(body, []byte{0})
		m, n, spaced := strings.Cut(string(head), " ")
		if !ok || !spaced || len(rest) < size {
			return "", "", errors.New("it is malformed")
		}
		if n == name {
			return m, hex.EncodeToString(rest[:size]), nil
		}
		body = rest[size:]
	}
	return "", "", nil
}

// findConfigs reads every config.cue in a directory at the root of commit, which the
// clone r holds. It fetches those files with fetch, and no other. hold runs what
// reads the clone, under its repository's lock where another process can replace it.
func (s *Stores) findConfigs(ctx context.Context, repo Repo, r repo, commit string, hold func(func() error) error, fetch func(ids []string) error) (_ rootConfigs, err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("look for the stores of %s: %w", repo, err)
		}
	}()
	fetched := map[string]bool{}
	for {
		var found rootConfigs
		var lacked []treeFile
		err := hold(func() error {
			files, err := r.rootConfigFiles(ctx, commit)
			if err != nil {
				return err
			}
			if lacked, err = r.lacking(ctx, files); err != nil || len(lacked) > 0 || len(files) == 0 {
				return err
			}
			ids := make([]string, len(files))
			for i, f := range files {
				ids[i] = f.blob
			}
			blobs, err := source{repo: r}.Blobs(ctx, "", ids)
			for i, f := range files {
				found = append(found, readRootConfig(f.dir, blobs[ids[i]]))
			}
			return err
		})
		if err != nil {
			return nil, err
		}
		if len(lacked) == 0 {
			return found, nil
		}
		ids := make([]string, len(lacked))
		for i, f := range lacked {
			ids[i] = f.blob
			if fetched[f.blob] {
				return nil, r.unreadable(fmt.Errorf("it does not hold blob %s, which was just fetched", f.blob))
			}
			fetched[f.blob] = true
		}
		if err := fetch(ids); err != nil {
			return nil, err
		}
	}
}

// findIn is findConfigs for the clone of a registered repository, that of st.
func (s *Stores) findIn(ctx context.Context, st Store, commit string) (rootConfigs, error) {
	r := s.repo(st)
	return s.findConfigs(ctx, st.Repo, r, commit,
		func(f func() error) error { return s.withRepo(ctx, st, f) },
		func(ids []string) error {
			host, err := s.hostedRepo(ctx, nil, st)
			if err == nil {
				err = host.FetchObjects(ctx, r.dir, ids)
			}
			if err != nil {
				return s.hostError(st, err)
			}
			return nil
		})
}

// lackingConfigs returns the config.cue files that the clone of a repository must
// hold before its branch is at commit, and does not: that in the directory of each
// store registered there, whichever store it names. A store with none there needs
// none. The caller holds the repository's lock.
func (r repo) lackingConfigs(ctx context.Context, stores []Store, commit string) ([]treeFile, error) {
	var files []treeFile
	for _, st := range stores {
		file, err := r.file(ctx, st.at(commit), docformat.ConfigFile)
		if err != nil {
			return nil, err
		}
		files = append(files, file...)
	}
	return r.lacking(ctx, files)
}
