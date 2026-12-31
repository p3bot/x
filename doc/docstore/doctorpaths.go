package docstore

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"

	"github.com/p3bot/x/doc/internal/access"
)

// fanOut is the name of a directory that git keeps loose objects in.
var fanOut = regexp.MustCompile(`^[0-9a-f]{2}$`)

// dirCheck checks the directories that one store's commands write, and those of
// its repository.
type dirCheck struct {
	*doctor
	e *exam
	// machine is the results for directories that other stores write too.
	machine, store []CheckResult
}

// storeArea is the directories under one root of a store that are written for
// one purpose.
type storeArea struct {
	code, root, need string
	// cost is what this run lost to a directory it could not write, or "".
	cost string
}

// checkStoreDirs checks the directories that only commands on this store write,
// and those of its repository, once for the stores in it.
// It comes after the checks of the machine's paths, whose results it does not
// repeat.
func (d *doctor) checkStoreDirs(e *exam) (machine, store []CheckResult) {
	c := &dirCheck{doctor: d, e: e}
	l, key := d.stores.layout, e.st.Key
	const edits = "every edit and save needs"
	repo := l.repoDir(e.st.repoKey)
	switch {
	case e.st.hosted():
		// Every sync writes the clone, so a store that is read-only here needs it.
		if e.first("directories") {
			c.repository(storeArea{code: CheckStoreUnwritable, root: repo, need: "every sync needs"})
			state := l.repoStateDir(e.st.repoKey)
			c.judge(storeArea{code: CheckStoreUnwritable, root: state, need: "every sync needs"}, state)
		}
	case !e.settings.readOnly():
		c.repository(storeArea{code: CheckStoreUnwritable, root: repo, need: edits})
	}
	if !e.settings.readOnly() {
		records := storeArea{code: CheckStoreUnwritable, root: l.recordsDir(key), need: edits}
		for _, dir := range []string{l.recordsDir(key), l.checkoutsDir(key), l.claimsDir(key)} {
			c.judge(records, dir)
		}
		c.tree(records, filepath.Join(l.recordsDir(key), "staged"), 1)
		c.tree(records, l.scratchDir(key), 1)
		copies := filepath.Join(l.copiesRoot(), key)
		c.tree(storeArea{code: CodeAgentRootUnwritable.String(), root: copies, need: "checkouts need"}, copies, 2)
	}
	// A read copies an attachment out, so a store that is read-only here needs it.
	reads := l.readsDir(key)
	c.tree(storeArea{code: CodeAgentRootUnwritable.String(), root: reads, need: "copies made for reading need"}, reads, 1)
	return c.machine, c.store
}

func (c *dirCheck) repository(a storeArea) {
	// A missing repository is STORE_UNREADABLE.
	if _, err := os.Stat(a.root); errors.Is(err, fs.ErrNotExist) {
		return
	}
	c.judge(a, a.root)
	objects := filepath.Join(a.root, "objects")
	// Git writes an object into the directory of its first two digits, which an
	// earlier command may have left to another user.
	for _, name := range c.list(a, objects) {
		if fanOut.MatchString(name) {
			c.judge(a, filepath.Join(objects, name))
		}
	}
	// A fetch into a partial clone writes a pack, and no loose object.
	pack := a
	if c.e.cloneErr != nil {
		pack.cost = "this run's fetch of the host's head failed on it, " + c.e.judgedAtClone()
	}
	c.judge(pack, filepath.Join(objects, "pack"))
	for _, ref := range []string{"refs", "refs/heads", "refs/locks", "refs/locks/" + c.e.st.Name} {
		c.judge(a, filepath.Join(a.root, filepath.FromSlash(ref)))
	}
}

// tree judges dir, and the directories below it to the given depth.
func (c *dirCheck) tree(a storeArea, dir string, depth int) {
	if depth == 0 {
		c.judge(a, dir)
		return
	}
	for _, name := range c.list(a, dir) {
		c.tree(a, filepath.Join(dir, name), depth-1)
	}
}

// list judges dir and returns the names of the directories in it.
func (c *dirCheck) list(a storeArea, dir string) []string {
	ok := c.judge(a, dir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		unreadable := a.root == c.stores.layout.repoDir(c.e.st.repoKey) && hasCode(c.e.unread, CodeStoreUnreadable)
		if ok && !unreadable && !errors.Is(err, fs.ErrNotExist) {
			c.store = append(c.store, c.incomplete(c.e.st.AddressName, "what "+dir+" holds", err)...)
		}
		return nil
	}
	var names []string
	for _, entry := range entries {
		if entry.IsDir() {
			names = append(names, entry.Name())
		}
	}
	return names
}

// judge reports whether this user can create files in dir, or in its nearest
// parent while it does not exist. A directory that cannot is one result of the
// run, however many stores need it.
func (c *dirCheck) judge(a storeArea, dir string) bool {
	at := access.Existing(dir)
	err := access.Dir(at)
	if err == nil {
		return true
	}
	if c.unwritable[at] {
		return false
	}
	c.unwritable[at] = true
	r := CheckResult{
		Level: LevelError, Code: a.code, Subject: c.e.st.AddressName,
		Problem: fmt.Sprintf("this user cannot write files in %s, which %s: %v", at, a.need, err),
		Fix:     fixWritable(at),
	}
	if a.cost != "" {
		r.Problem += "; " + a.cost
	}
	// at is dir or a parent of it, so one outside the store's root is above it.
	if rel, err := filepath.Rel(a.root, at); err != nil || !filepath.IsLocal(rel) {
		r.Subject = ""
		c.machine = append(c.machine, r)
	} else {
		c.store = append(c.store, r)
	}
	return false
}
