# p3bot/x

Go packages for building command-line tools that people and AI agents can both use.

An agent that runs a CLI needs more than a message on stderr. It needs to know what went wrong, what to run next, and whether a retry is worthwhile. x gives a Go CLI those answers in one consistent form, along with the plumbing every CLI ends up writing. The [p3bot](https://github.com/p3bot) tools are built on it.

```console
$ mycli
Error: main is locked
  Code:   BRANCH_LOCKED
  Holder: sam
  Fix:    mycli unlock main
```

Add `--json` and the same error arrives as a JSON envelope. Either way, the process exits 5, for a conflict.

## Why x

- **Errors an agent can act on.** Each has a stable code, a fix, and an exit code from one small set. A misspelled code does not compile.
- **Partial failures reported honestly.** A command that fails part-way returns what it did and what it could not do in one reply.
- **Text and JSON from the same call.** Return a table or a record, and your CLI prints it for a terminal, a pipe, or `--json`.
- **No lock-in for libraries.** An error type joins in by implementing a small interface, without importing x.
- **Clean interrupts.** Ctrl-C cancels a context, and the process still exits with the code a shell expects.
- **Ships your agent skill.** Install your CLI's `SKILL.md` for the coding agents on a machine, and touch only the copies you own.
- **Pure Go.** No cgo.

## Install

```bash
go get github.com/p3bot/x@latest
```

x needs Go 1.27 or later. It is used on Linux and macOS. It compiles for Windows, but is not tested there.

## Example

Your `main` is three lines:

```go
func main() {
	err := interrupt.Run(cli.Execute)
	err = output.New(os.Stdout, os.Stderr, mode.Modes{}).Err(err)
	os.Exit(fault.ExitCode(err))
}
```

Declare a code, and return it as an error with a fix. This is the `cli` package behind the output above:

```go
package cli

import (
	"context"
	"os"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/clikit/interrupt"
	"github.com/p3bot/x/clikit/mode"
	"github.com/p3bot/x/clikit/output"
)

var codeBranchLocked = fault.MustDomain("BRANCH_LOCKED", fault.ExitConflict)

func Execute(ctx context.Context) error {
	json := len(os.Args) > 1 && os.Args[1] == "--json"
	modes, err := mode.Detect("mycli", mode.Flags{JSON: json}, mode.ProcessEnv())
	out := output.New(os.Stdout, os.Stderr, modes)
	if err == nil {
		err = unlock(ctx)
	}
	return out.Err(interrupt.Outcome(ctx, err))
}

func unlock(context.Context) error {
	return codeBranchLocked.New("main is locked", "mycli unlock main").
		WithDetails([2]string{"holder", "sam"})
}
```

## Packages

| Import path | What it gives you |
| --- | --- |
| `clikit/...` | Errors and exit codes, output, runtime modes, signals, durations, versions, user directories, name matching, atomic file writes, and file locks |
| `skill`, `skill/catalog` | Install, list, and uninstall your CLI's agent skill, and detect which coding agents are installed |
| `git/...` | Isolated git runs, a repository's refs as an atomic compare-and-swap store, and locks held in the repository. Needs git 2.31 or later |
| `doc/...` | A store of text documents in git, local or on GitHub, with search, checkouts, and metadata. It is the store behind [kb](https://github.com/p3bot/kb) |

All of them are in one module, versioned together.

## Documentation

- [Package reference](https://pkg.go.dev/github.com/p3bot/x), or `go doc github.com/p3bot/x/clikit/fault` for any package
- [Building a CLI on x](docs/building-a-cli.md): how the packages fit together

x is on v0, so APIs can still change between minor versions. The coded-error interfaces in `clikit/fault` are the exception: they have been frozen since `v0.1.0`.

## Licence

[Mozilla Public License 2.0](LICENSE)
