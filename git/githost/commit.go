package githost

import (
	"fmt"

	"github.com/p3bot/x/git/gitcli"
)

// Signature is a commit author or committer. A zero When is dated by the
// host.
type Signature = gitcli.Signature

// GitInvocation is a traced git run, with its credentials redacted.
type GitInvocation = gitcli.Event

// Commit is a commit as the host holds it.
type Commit struct {
	ID        string
	Tree      string
	Parents   []string
	Author    Signature
	Committer Signature
	Message   string
}

// CommitSpec is a commit to create on the host.
type CommitSpec struct {
	// Tree is the commit's tree id, or "" for the empty tree.
	Tree    string
	Parents []string
	Message string
	Author  Signature
	// Committer nil commits with the author's name and email, dated by the
	// host.
	Committer *Signature
}

func (s CommitSpec) validate() error {
	if s.Tree != "" {
		if err := validateID(s.Tree); err != nil {
			return fmt.Errorf("githost: commit tree: %w", err)
		}
	}
	for _, p := range s.Parents {
		if err := validateID(p); err != nil {
			return fmt.Errorf("githost: commit parent: %w", err)
		}
	}
	if err := s.Author.Validate(); err != nil {
		return fmt.Errorf("githost: commit author %w", err)
	}
	if s.Committer != nil {
		if err := s.Committer.Validate(); err != nil {
			return fmt.Errorf("githost: commit committer %w", err)
		}
	}
	return nil
}

// RepoInfo is what the host says about the repository.
type RepoInfo struct {
	// DefaultBranch is the branch name, such as "main", without refs/heads/.
	DefaultBranch string
	Visibility    Visibility
}

// Visibility is who can read a repository. A repository on this machine is
// VisibilityPrivate.
type Visibility int

// Visibilities. The zero Visibility is not one.
const (
	VisibilityPrivate Visibility = iota + 1
	VisibilityInternal
	VisibilityPublic
)

func (v Visibility) String() string {
	switch v {
	case VisibilityPrivate:
		return "private"
	case VisibilityInternal:
		return "internal"
	case VisibilityPublic:
		return "public"
	}
	return fmt.Sprintf("Visibility(%d)", int(v))
}

// Remote is how plain git reaches the repository: its URL, and the config
// entries and network values a gitcli.Git for clone and fetch needs, which
// carry any credential.
type Remote struct {
	URL     string
	Config  []gitcli.ConfigEntry
	Network gitcli.Network
}
