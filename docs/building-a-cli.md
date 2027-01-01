# Building a CLI on x

How the packages fit together in a CLI. It covers only what the package documentation does not: run `go doc github.com/p3bot/x/clikit/fault`, and the same for any other package, for the API.

## Print each error once

The CLI prints its errors through its own `Output`, and `main` prints any error that still reaches it unprinted. With cobra, set `SilenceErrors` on the root command, or cobra prints each error as well.

At the error boundary, pass the error through `interrupt.Outcome` before `Output.Err`. Without it, a run that a signal stopped reports an `UNKNOWN` cancellation instead of `INTERRUPTED`.

## Coded errors

- An error type needs no import of x to carry a code: implementing `Code() string` is enough. `Fix`, `ValidValues`, `RetryAfter`, `ExitCode` and `Details` are optional, and are read from the same error. Their signatures are in `go doc github.com/p3bot/x/clikit/fault`
- The package that raises a domain code declares it, once, with `fault.MustDomain`. A CLI returns a shared module's coded errors unchanged and never declares their codes again

## Commands on several items

A command that fails part-way still reports what it did. `fault.Rollup` turns the failures into one error, and `fault.WithResult` carries the result on it:

```go
rollup := fault.Rollup{Summary: "stores not synced", Retry: func(items []string) string {
	return "kb sync " + strings.Join(items, " ")
}}
if err := rollup.Err(len(stores), failures); err != nil {
	return fault.WithResult(err, report, warnings...)
}
return out.Data(report, warnings...)
```

The fix of the rolled-up error is the first that applies:

1. `Retry` over the failed items, when the result is transient and `Retry` is set
2. The fix that every failure shares, when it is not empty
3. A pointer to the fix shown for each item

Add a `RollupRule` that returns one code for the whole command only when one action fixes every failure. Otherwise leave the result as `PARTIAL_FAILURE`.

## Skill commands

The commands are thin calls to `Install`, `List` and `Uninstall` in `skill`, with `catalog.ProcessEnv()`. Their errors already carry a code and a fix, so return them unchanged.

- Each can return results together with an error. Print the results first
- A `Copy` with no `Agents` is one that no installed agent claims. Print it with an empty agents column
- A refused permission is `PERMISSION_DENIED`, except where `Install` cannot read or write a skills directory, which is `NO_SKILLS_ROOT`. `Install` returns `PERMISSION_DENIED` only for a `SKILL.md` it cannot read, and then writes nothing

```go
//go:embed skill.md
var skillText string

func runSkillInstall(cmd *cobra.Command, args []string) error {
	s, err := skill.New("mycli", skillText)
	if err != nil {
		return err
	}
	written, err := s.Install(catalog.ProcessEnv(), skill.Global, args)
	for _, path := range written {
		fmt.Fprintln(cmd.OutOrStdout(), path)
	}
	return err
}
```
