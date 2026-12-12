package gittest

import (
	"context"
	"testing"

	"github.com/p3bot/x/git/gitcli"
	"github.com/p3bot/x/git/githost"
)

// ContractFilesBytes is ContractFiles as the in-memory host stores a tree.
func ContractFilesBytes() map[string][]byte {
	files := make(map[string][]byte, len(ContractFiles))
	for p, c := range ContractFiles {
		files[p] = []byte(c)
	}
	return files
}

// SeededMemory returns an in-memory host whose default branch holds one
// commit of ContractFiles.
func SeededMemory(t testing.TB) *githost.Memory {
	t.Helper()
	m := githost.NewMemory(nil)
	ctx := context.Background()
	sig := githost.Signature{Name: CommitName, Email: CommitEmail}
	id, _, err := m.CreateCommit(ctx, githost.CommitSpec{Tree: m.PutTree(ContractFilesBytes()), Message: "gittest fixture\n", Author: sig})
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = m.Transact(ctx, githost.Transaction{Updates: []githost.RefUpdate{
		{Name: "refs/heads/" + Branch, Old: githost.Absent(), New: githost.At(id)},
	}})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// SeededLocal returns a githost.Local over a new bare repository whose
// default branch holds one commit of ContractFiles, run with the process
// environment under Hermetic.
func SeededLocal(t testing.TB, opts githost.LocalOptions) *githost.Local {
	t.Helper()
	Hermetic(t)
	dir, _ := BareWithTree(t, ContractFiles)
	opts.Env = gitcli.ProcessEnv()
	l, err := githost.NewLocal(dir, opts)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// SeededFakeGitHub returns a fake GitHub host whose default branch holds one
// commit of ContractFiles.
func SeededFakeGitHub(t testing.TB) *FakeGitHub {
	t.Helper()
	return NewFakeGitHub(t, FakeGitHubOptions{Files: ContractFiles})
}
