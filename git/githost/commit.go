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
	// Message is the commit message. The GitHub API reports it without its
	// trailing whitespace, so a reader never depends on a final newline.
	Message string
}

// CommitSpec is a commit to create on the host.
type CommitSpec struct {
	// Tree is the commit's tree id, or "" for the empty tree, which every
	// driver accepts without the tree being created first.
	Tree    string
	Parents []string
	Message string
	Author  Signature
	// Committer nil commits with the author's name and email, dated by the
	// host. A zero Author.When is dated by the host too, which is what a
	// lock commit wants on the GitHub driver: the host's clock is the
	// lock's start.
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
	// ID is the host's opaque id of the repository, which a rename or a transfer
	// keeps and another repository never has. It is empty for a host that has
	// no such id, such as a repository on this machine.
	ID string
	// Owner and Name are where the repository is now, as the host spells them,
	// which differ from the driver's when it was renamed or transferred. They
	// are empty for a host that has no such address.
	Owner, Name string
	// DefaultBranch is the branch name, such as "main", without refs/heads/.
	DefaultBranch string
	// Visibility is who can read the repository. A value the host reports
	// that a driver does not know reads as VisibilityPublic, unless the host
	// also says the repository is private. Callers warn of exposure from a
	// public reading. They do not choose a policy from it.
	Visibility Visibility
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
