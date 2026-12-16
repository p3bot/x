package gitcli

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"github.com/p3bot/x/clikit/fault"
)

// CodeGitUnavailable is the error code of every git use when git is missing
// or older than MinVersion.
var CodeGitUnavailable = fault.MustDomain("GIT_UNAVAILABLE", fault.ExitConfig)

// Version is a git release version.
type Version struct {
	Major, Minor, Patch int
}

// MinVersion is the oldest git gitcli runs: 2.31 added GIT_CONFIG_COUNT, the
// only way a config entry reaches git off the command line.
var MinVersion = Version{Major: 2, Minor: 31}

func (v Version) String() string { return fmt.Sprintf("%d.%d.%d", v.Major, v.Minor, v.Patch) }

// Less reports whether v is an older release than w.
func (v Version) Less(w Version) bool {
	if v.Major != w.Major {
		return v.Major < w.Major
	}
	if v.Minor != w.Minor {
		return v.Minor < w.Minor
	}
	return v.Patch < w.Patch
}

// parseVersion reads the output of git --version, such as "git version
// 2.45.1", "git version 2.39.3 (Apple Git-146)", or "git version
// 2.45.1.windows.1".
func parseVersion(out string) (Version, bool) {
	rest, ok := strings.CutPrefix(strings.TrimSpace(out), "git version ")
	if !ok {
		return Version{}, false
	}
	fields := strings.Fields(rest)
	if len(fields) == 0 {
		return Version{}, false
	}
	parts := strings.Split(fields[0], ".")
	if len(parts) < 2 {
		return Version{}, false
	}
	var nums [3]int
	for i := 0; i < len(nums) && i < len(parts); i++ {
		n, err := strconv.Atoi(leadingDigits(parts[i]))
		if err != nil {
			return Version{}, false
		}
		nums[i] = n
	}
	return Version{Major: nums[0], Minor: nums[1], Patch: nums[2]}, true
}

func leadingDigits(s string) string {
	end := 0
	for end < len(s) && s[end] >= '0' && s[end] <= '9' {
		end++
	}
	return s[:end]
}

// versionCheck is the outcome of checking one git binary. Holding slot,
// rather than a mutex, lets a waiter give up when its context ends.
type versionCheck struct {
	slot    chan struct{}
	done    bool
	version Version
	err     error
}

// versionChecks holds one versionCheck per git binary path, so each binary
// is checked once per process however many Git values run it.
var versionChecks sync.Map

const unavailableFix = "Install git 2.31 or later and put it on PATH"

// CheckVersion returns the version of git, or a GIT_UNAVAILABLE error when
// git is missing, cannot be run, or is older than MinVersion. Every run
// calls it first. A binary's outcome is decided once per process; only a
// check cut short by ctx is retried.
func (g *Git) CheckVersion(ctx context.Context) (Version, error) {
	if g.lookErr != nil {
		return Version{}, CodeGitUnavailable.New("git is not installed or not on PATH", unavailableFix).
			WithDetails([2]string{"minimum", MinVersion.String()}).
			WithCause(g.lookErr)
	}
	entry, _ := versionChecks.LoadOrStore(g.path, &versionCheck{slot: make(chan struct{}, 1)})
	check := entry.(*versionCheck)
	select {
	case check.slot <- struct{}{}:
	case <-ctx.Done():
		return Version{}, fmt.Errorf("git --version: %w", ctx.Err())
	}
	defer func() { <-check.slot }()
	if check.done {
		return check.version, check.err
	}
	v, final, err := g.checkVersion(ctx)
	if final {
		check.done, check.version, check.err = true, v, err
	}
	return v, err
}

// checkVersion runs git --version and reports whether its outcome is final:
// it is not when ctx ended the run or git could not be started.
func (g *Git) checkVersion(ctx context.Context) (Version, bool, error) {
	out, err := g.exec(ctx, invocation{args: []string{"--version"}, env: g.isolatedEnv(g.config, nil, nil), config: g.config})
	if err != nil {
		if ctx.Err() != nil {
			return Version{}, false, err
		}
		_, exited := errors.AsType[*ExitError](err)
		return Version{}, exited, g.unavailable("git could not be run: "+err.Error(), err)
	}
	v, ok := parseVersion(string(out))
	if !ok {
		return Version{}, true, g.unavailable(fmt.Sprintf("git --version printed an unrecognised version: %q", strings.TrimSpace(string(out))), nil)
	}
	if v.Less(MinVersion) {
		return v, true, CodeGitUnavailable.New(
			fmt.Sprintf("git %s is older than the minimum %s", v, MinVersion), unavailableFix,
		).WithDetails(
			[2]string{"version", v.String()},
			[2]string{"minimum", MinVersion.String()},
			[2]string{"path", g.path},
		)
	}
	return v, true, nil
}

func (g *Git) unavailable(message string, cause error) error {
	e := CodeGitUnavailable.New(message, unavailableFix).WithDetails(
		[2]string{"minimum", MinVersion.String()},
		[2]string{"path", g.path},
	)
	if cause != nil {
		e = e.WithCause(cause)
	}
	return e
}
