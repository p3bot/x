package skill

import (
	"maps"
	"path/filepath"
	"slices"

	"github.com/p3bot/x/skill/catalog"
)

// Copy is one installed copy of the skill: the path of its SKILL.md, and the
// ids, sorted, of the installed agents whose candidate roots include it.
type Copy struct {
	Path   string
	Agents []string
}

// List returns the owned copies at loc, sorted by path: every candidate root
// of an installed agent with a skills concept whose <root>/<id> passes the
// ownership rule that Install and Uninstall apply. A foreign copy is not
// listed. It is empty, not an error, when nothing is installed or no agent is.
// It returns ErrNoSkillsRoot when env lacks the directory loc's roots start
// from, and the error when a skill directory cannot be inspected.
func (s Skill) List(env catalog.Env, loc Location) ([]Copy, error) {
	if err := s.check(env, loc); err != nil {
		return nil, err
	}
	owned := make(map[string]bool)
	claims := make(map[string][]string)
	for _, d := range installedSet(env) {
		for _, root := range candidateRoots(scopeAt(d, loc)) {
			isOwned, seen := owned[root]
			if !seen {
				st, err := s.inspect(filepath.Join(root, s.id))
				if err != nil {
					return nil, err
				}
				isOwned = st.kind == ownedCopy
				owned[root] = isOwned
			}
			if isOwned {
				claims[root] = append(claims[root], d.Agent.ID)
			}
		}
	}
	copies := make([]Copy, 0, len(claims))
	for _, root := range slices.Sorted(maps.Keys(claims)) {
		copies = append(copies, Copy{Path: filepath.Join(root, s.id, FileName), Agents: claims[root]})
	}
	return copies, nil
}
