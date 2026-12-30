package skill

import (
	"path/filepath"
	"slices"
	"strings"

	"github.com/p3bot/x/skill/catalog"
)

// Copy is one installed copy of the skill: the path of its SKILL.md, and the
// ids, sorted, of the installed agents whose candidate roots include it. Agents
// is empty when no installed agent claims the copy.
type Copy struct {
	Path   string
	Agents []string
}

// List returns the owned copies at loc, sorted by path: every candidate root
// of a catalog agent, installed or not, whose <root>/<id> passes the ownership
// rule that Install and Uninstall apply. An agent's binary can be missing or
// out of this process's reach while its copy remains, so an empty result means
// that no root holds a copy. A foreign copy is not listed.
// Roots that are one directory, as through a symbolic link, hold one copy: its
// path is the first by which an installed agent reaches it, or the first of all
// when none does.
// It returns ErrNoSkillsRoot when env lacks the directory loc's roots start
// from. A skill directory that cannot be inspected, ErrNoAccess when
// permission is refused, does not stop the search:
// List returns the copies it found with the error, or several errors joined.
func (s Skill) List(env catalog.Env, loc Location) ([]Copy, error) {
	if err := s.check(env, loc); err != nil {
		return nil, err
	}
	owned := make(map[string]bool)
	type found struct {
		root    string
		claimed bool
		agents  []string
	}
	var dirs []found
	var errs []error
	for _, d := range skillsAgents(env) {
		installed := d.Binary.Found
		for _, root := range candidateRoots(scopeAt(d, loc)) {
			isOwned, seen := owned[root]
			if !seen {
				st, err := s.inspectExisting(filepath.Join(root, s.id))
				if err != nil {
					errs = append(errs, accessErr(err))
				}
				isOwned = st.kind == ownedCopy
				owned[root] = isOwned
			}
			if !isOwned {
				continue
			}
			i := slices.IndexFunc(dirs, func(f found) bool { return sameDir(f.root, root) })
			if i < 0 {
				i = len(dirs)
				dirs = append(dirs, found{root: root, claimed: installed})
			}
			f := &dirs[i]
			if installed && !f.claimed || installed == f.claimed && root < f.root {
				f.root, f.claimed = root, installed
			}
			// One agent can reach a directory through two of its roots.
			if installed && !slices.Contains(f.agents, d.Agent.ID) {
				f.agents = append(f.agents, d.Agent.ID)
			}
		}
	}
	copies := make([]Copy, len(dirs))
	for i, f := range dirs {
		copies[i] = Copy{Path: filepath.Join(f.root, s.id, FileName), Agents: f.agents}
	}
	slices.SortFunc(copies, func(a, b Copy) int { return strings.Compare(a.Path, b.Path) })
	return copies, joinErrors(errs)
}
