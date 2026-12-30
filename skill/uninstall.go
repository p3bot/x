package skill

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/p3bot/x/clikit/atomicfile"
	"github.com/p3bot/x/skill/catalog"
)

// Outcome is what uninstall did at one skills root.
type Outcome string

// Uninstall outcomes, as the skill uninstall report prints them.
const (
	Removed Outcome = "removed"
	Absent  Outcome = "absent"
	Kept    Outcome = "kept"
)

// Removal is uninstall's result at one skills root: the skill directory
// <root>/<id>, the outcome, and for Kept the reason.
type Removal struct {
	Outcome Outcome
	Dir     string
	Reason  string
}

// Uninstall removes the skill's owned copies from every candidate root of the
// target agents at loc, and returns one Removal per root, sorted by
// directory. With no agents named it covers the installed agents, and every
// other copy List reports, once and by the path List gives it; having nothing
// to remove is not an error. Named agents need not be installed. A directory is
// removed only when it holds SKILL.md alone, as a regular file whose
// frontmatter name is the id. With named agents, a root that an installed agent
// outside the targets also claims is never touched: it is Kept, naming the
// claiming agents, or Absent when it holds no copy. A claim covers the
// directory, so it holds when the two reach it by different paths, as through a
// symbolic link.
//
// An I/O error at one root, ErrNoAccess when permission is refused, does not
// stop the others: Uninstall returns the other roots' removals with the error,
// or several errors joined. A copy whose directory cannot be removed keeps its
// SKILL.md, so uninstall can be retried.
//
// It returns ErrNoSkillsRoot when env lacks the directory loc's roots start from.
func (s Skill) Uninstall(env catalog.Env, loc Location, agents []string) ([]Removal, error) {
	if err := s.check(env, loc); err != nil {
		return nil, err
	}
	targets := skillsAgents(env)
	// The installed agents outside the targets, whose claims block removal.
	// The default set targets every agent, so it has none.
	var outside []catalog.Detection
	if len(agents) > 0 {
		var err error
		if targets, err = s.namedAgents(env, opUninstall, agents); err != nil {
			return nil, err
		}
		outside = slices.DeleteFunc(installedSet(env), func(d catalog.Detection) bool {
			return slices.Contains(agents, d.Agent.ID)
		})
	}
	// Each root, and whether it is reported when it holds no owned copy. In the
	// default set, a root only agents that are not installed use is not.
	roots := make(map[string]bool)
	for _, d := range targets {
		for _, root := range candidateRoots(scopeAt(d, loc)) {
			roots[root] = roots[root] || d.Binary.Found || len(agents) > 0
		}
	}

	// The roots that have their own Removal. Another path to one of them, by an
	// agent that is not installed, is the same copy and is not reported again.
	var distinct []string
	for root, reported := range roots {
		if reported {
			distinct = append(distinct, root)
		}
	}

	var out []Removal
	var errs []error
	for _, root := range slices.Sorted(maps.Keys(roots)) {
		dir := filepath.Join(root, s.id)
		if claimants := claimantsOf(outside, loc, root); len(claimants) > 0 {
			// A claimed root is never touched, so whose copy it holds does not matter.
			r := Removal{Outcome: Absent, Dir: dir}
			if _, err := os.Lstat(dir); err == nil {
				r = Removal{Outcome: Kept, Dir: dir, Reason: "claimed by " + strings.Join(claimants, ",")}
			} else if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
				errs = append(errs, accessErr(err))
				continue
			}
			out = append(out, r)
			continue
		}
		if !roots[root] {
			if slices.ContainsFunc(distinct, func(r string) bool { return sameDir(r, root) }) {
				continue
			}
			distinct = append(distinct, root)
			st, err := s.inspectExisting(dir)
			if err != nil {
				errs = append(errs, accessErr(err))
				continue
			}
			if st.kind != ownedCopy {
				continue
			}
		}
		r, err := s.removeOwned(dir)
		if err != nil {
			errs = append(errs, accessErr(err))
			continue
		}
		out = append(out, r)
	}
	return out, joinErrors(errs)
}

// claimantsOf returns the ids, in the order of agents, of those with a
// candidate root at loc that is the same directory as root.
func claimantsOf(agents []catalog.Detection, loc Location, root string) []string {
	var out []string
	for _, d := range agents {
		if slices.ContainsFunc(candidateRoots(scopeAt(d, loc)), func(r string) bool {
			return sameDir(r, root)
		}) {
			out = append(out, d.Agent.ID)
		}
	}
	return out
}

// sameDir reports whether the paths a and b are equal or both lead to one
// existing directory. A path that cannot be read matches only an equal path.
func sameDir(a, b string) bool {
	if a == b {
		return true
	}
	ai, aerr := os.Stat(a)
	bi, berr := os.Stat(b)
	return aerr == nil && berr == nil && os.SameFile(ai, bi)
}

// removeOwned deletes dir when it holds SKILL.md alone and that copy is
// owned, and reports why it kept dir otherwise.
func (s Skill) removeOwned(dir string) (Removal, error) {
	kept := func(reason string) (Removal, error) {
		return Removal{Outcome: Kept, Dir: dir, Reason: reason}, nil
	}
	st, err := s.inspectExisting(dir)
	switch {
	case err != nil:
		return Removal{}, err
	case st.kind == noEntry:
		return Removal{Outcome: Absent, Dir: dir}, nil
	case st.kind == foreignCopy:
		return kept(st.reason)
	case st.kind == bareDir || !st.alone:
		return kept("directory does not hold " + FileName + " alone")
	}
	file := filepath.Join(dir, FileName)
	// Two removes, not RemoveAll: a file created in dir since the check makes
	// the second fail rather than deleting a file the skill does not own.
	if err := os.Remove(file); err != nil {
		return Removal{}, err
	}
	if err := os.Remove(dir); err != nil {
		// Without SKILL.md every later run would keep dir as not owned.
		if restoreErr := atomicfile.Write(file, st.data, 0o644); restoreErr != nil {
			err = errors.Join(err, fmt.Errorf("restore after failed removal: %w", restoreErr))
		}
		return Removal{}, err
	}
	return Removal{Outcome: Removed, Dir: dir}, nil
}
