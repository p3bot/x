# Releasing

A release is an annotated `vX.Y.Z` tag at the repository root, pushed to origin. The `v` is required. Tag only when the user asks.

1. Commit and push the work, so that the tree is clean and `main` is level with `origin/main`
2. List what is unreleased, after `git fetch --tags origin`: `git log --oneline "$(git describe --tags --abbrev=0)"..HEAD`
3. Run every check in [Commands](../AGENTS.md#commands). `go mod tidy` must leave no diff
4. Choose the version: minor for a breaking change or new API, patch for fixes only. The module stays on v0 until three CLIs have migrated; from v2 the module path gains `/v2`
5. Write the message to a file: `vX.Y.Z: <summary>`, a blank line, then what changes for importers, each paragraph starting `Breaking:`, `New:`, or `Changed:` where one applies. Give the steps an upgrade needs, and any change to the state, index, or store format. Check each claim against the diff
6. Tag and push that tag alone: `git tag -a vX.Y.Z -F <file>`, then `git push origin vX.Y.Z`
7. Verify with `git ls-remote --tags origin 'vX.Y.Z*'`: the `^{}` line is the released commit

A CLI takes the release in its own repository, with `go get github.com/p3bot/x@vX.Y.Z` and `go mod tidy`.

Never move, replace, or delete a published tag: clones do not pick up the change, and the Go module proxy may hold the original. Fix a bad release with a new version. Tags up to `v0.4.0` are lightweight; leave them.
