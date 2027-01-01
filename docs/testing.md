# Testing

Read this before adding tests to `git/` or `doc/`, or running the live GitHub tests. The offline checks are in [AGENTS.md](../AGENTS.md#commands).

## Parallel tests

- Every test in `doc/docstore` and `doc/docindex` starts with `t.Parallel()`, or `doc/docstore` alone takes about 19 minutes under `-race` instead of about 1, past the 10-minute limit of `go test`. `gittest.Main` in the `doc/docstore` `TestMain` makes the git environment hermetic for the whole process, which allows it
- Only a test that changes process state (`t.Setenv`, `gittest.LocalZone`) stays serial, so inject the state instead where the code takes it
- `git/githost` tests stay serial, since many check elapsed time against tight limits
- Most of the test time is git processes. Give a slow table its `t.Parallel()` in each subtest, but only where each subtest makes its own stores: subtests that share one hosted `backend` share its repositories by owner, so they stay serial

## Docstore backends

- `onEachBackend` runs a `doc/docstore` test on local stores and on hosted ones. Use it for every test of an operation that hosted stores support: reads, checkouts, writes, and `Doctor`'s checks of a store
- `onEachBackend` runs each test a third time with a store of another kind in the same repository, which must be unchanged at the end. `twoKinds` then puts its two stores in one

## Live GitHub tests

These tests act on a real GitHub repository. They are opt-in and never part of `go test ./...`.

### Contract run

```bash
GITHOST_LIVE_REPO=owner/repo go test ./git/githost -run TestGitHubLive
```

Warning: this writes to the repository. It writes only refs named for the run under `refs/heads/` and `refs/locks/`, and removes them. It also runs the rename test below if `GITHOST_LIVE_RENAME_REPO` is set.

It needs a token that can write the repository, from `GITHUB_TOKEN` or `gh`, and a default branch whose tree lacks the paths the suite reads as missing. `TestGitHubLiveCloneAndFetch` and `TestGitHubLiveBranchRule` write nothing, so a read-only token is enough for them.

### Rename run

```bash
GITHOST_LIVE_RENAME_REPO=owner/repo go test ./git/githost -run TestGitHubLiveRename
```

Warning: this renames the repository, and everyone who uses it sees the rename, so name a throwaway one. A failed rename back fails the run, naming both names, and leaves the repository under the run's name.

It needs a token with admin on the repository. It renames the repository to a run-named name, checks that `RepoInfo` at the old address gives the same id and the new name, and renames it back. It runs only when `GITHOST_LIVE_RENAME_REPO` names a repository, whether or not `GITHOST_LIVE_REPO` is set.
