// Package docstore keeps document stores on one machine: the registry of
// repositories and the stores in each, their clones, the search index over the
// stores, every read of a document, and the checkouts by which documents are
// edited. Every read comes from git objects at a recorded commit, never from a
// working tree.
//
// A store is a repository and a directory at its root, which has any name that its
// creator chose. It is found by content: a directory at the root that holds a
// config.cue with the format docstore. Deeper directories are not searched. One
// hosted repository can hold several stores, of any kinds, and Register adds them
// all. A local store has a repository of its own, and a directory with its name. A
// store can be moved to another directory with git, so all that remembers a commit
// remembers the store's directory there, and a store that its recorded directory no
// longer holds is served to nobody until Register finds it again.
//
// What is kept on a machine belongs to a repository or to a store. A repository
// has one clone, one lock file, which guards the clone and the state of every
// store in it, and one record of when it last synced and of this machine's last
// write to it. A store has its name, alias, and settings, its checkouts, and its
// part of the index. Forgetting a store removes what is its own, and the
// repository too once no other store of it is registered. A lock on the host
// names its store by the store's own name, so a store sees only its own, and no two
// stores of one repository can have one name.
//
// A store holds text documents of one kind, which its config.cue declares: a
// name, the extension of their files, and the syntax of their text. Every rule
// about a file, a title, or the index follows from the store's own kind. A tool
// gives the Kind it works with, and reads and changes the documents of stores of
// that kind alone: a document of another is refused as WRONG_KIND, never as not
// found. Links between documents cross kinds, as does the management of stores.
//
// A listing takes one filter: part of a path at one level of a named store, the id
// of a document, or text to find in the names of every store, directory, and
// document. One that matches nothing is NOT_FOUND, never an empty result.
//
// A checkout is one edit session: a copy of a document and its attachments
// under the agent root, with a record of the commit it was made from and, under
// an exclusive policy, of its lock. Checkin writes it back in one commit and
// Discard drops it. Both take the checkout's path, never an address, so that a
// session can end only the checkout it was given.
//
// Every tool uses the one DefaultLayout, and so shares its stores, their settings,
// and the index: a document has at most one live checkout on a machine, whichever
// tool made it. Another Layout is for tests, and is to the default one as another
// machine. Layouts must not share only some directories.
//
// Results are data. Anything worth telling a user besides the result is a
// field of it, never text, and a failed operation that still has a result
// carries it with fault.WithResult. The commands an error's fix names come from
// the caller's Vocabulary.
package docstore

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/p3bot/x/clikit/filelock"
	"github.com/p3bot/x/doc/docindex"
	"github.com/p3bot/x/git/gitcli"
	"github.com/p3bot/x/git/githost"
)

// Options configures a Stores.
type Options struct {
	Layout   Layout
	Settings Settings
	// OverrideSyncTTL, when not nil, is the sync TTL of every store for the
	// operations of this Stores, in place of what Settings and each store's own
	// settings say. It is never saved. Zero syncs each store that a read
	// covers, and a very large age syncs none but one that never synced, whose
	// last sync is in the future, or whose clone lacks this machine's own
	// write.
	OverrideSyncTTL *time.Duration
	// Kind is the kind of store the tool works with. It is required.
	Kind Kind
	// Git is the process state git runs with. Its zero value finds no git.
	Git gitcli.Env
	// GitHost is the process state hosted stores are reached with: the token,
	// the proxy, and the CA bundle. Its zero value has no token, so an operation
	// that needs the host is UNAUTHENTICATED.
	GitHost githost.Env
	// Trace receives an event after each git invocation and each request to a
	// host; nil is silent.
	Trace githost.Trace
	// RateLimitWait is called as an operation starts to wait for a host's rate
	// limit, before the wait, as githost.OnRateLimitWait says; nil is silent.
	RateLimitWait func(githost.RateLimitWait)
	// Host and PID say where a checkout lock was taken. An operation that takes
	// a lock fails when Host is empty.
	Host string
	PID  int
	// Now is the clock; nil is time.Now.
	Now func() time.Time
	// Rand is the source of store keys and ids; nil is crypto/rand.Reader.
	Rand io.Reader
}

// Stores is the document stores of one Layout. It holds no state between
// operations, so it is safe for concurrent use and beside other processes.
//
// Each operation's context bounds every wait inside it. Each first checks the
// Layout's state format, and fails with UPGRADE_REQUIRED, touching nothing,
// when a newer version of this module wrote it.
type Stores struct {
	layout      Layout
	settings    Settings
	overrideTTL *time.Duration
	kind        Kind
	env         gitcli.Env
	git         *gitcli.Git
	trace       githost.Trace
	onWait      func(githost.RateLimitWait)
	// gitHub is how a GitHub repository is reached. Only tests set its URLs.
	gitHub     githost.GitHubOptions
	host       string
	pid        int
	now        func() time.Time
	rand       io.Reader
	migrations []migration
	// release is replaced only by tests, as a real release does not fail.
	release func(*filelock.Lock) error
	// sleep and wrapDriver are replaced only by tests, to run the retry loop
	// without waiting and to change how the host answers.
	sleep      func(ctx context.Context, d time.Duration) error
	wrapDriver func(githost.Driver) githost.Driver
	// headWait bounds a read's wait for a host's head. Only tests shorten it.
	headWait time.Duration
	// rebaseStep is replaced only by tests, to end a rebase between its steps.
	rebaseStep func()
	// opened is replaced only by tests, to run another command between the read
	// of a checkout's record and the lock of its repository.
	opened func()
	// checkIndex is replaced only by tests, to change what the index's check finds.
	checkIndex func(ctx context.Context, path string) error
	// formerDirs is the directory of each store, by key, for checkout records from
	// before they held one. Only Doctor sets it, as it reads state that it does not
	// migrate.
	formerDirs map[string]string
}

// New returns the Stores of opts. It reads and creates nothing.
func New(opts Options) (*Stores, error) {
	if err := opts.Layout.validate(); err != nil {
		return nil, err
	}
	if opts.Kind.Name == "" {
		return nil, errNoKind
	}
	if err := opts.Kind.Check(); err != nil {
		return nil, fmt.Errorf("docstore: the kind of the tool's stores: %w", err)
	}
	if opts.PID < 0 {
		return nil, fmt.Errorf("docstore: process id %d is negative", opts.PID)
	}
	if opts.OverrideSyncTTL != nil && *opts.OverrideSyncTTL < 0 {
		return nil, fmt.Errorf("docstore: the sync TTL %s is negative", *opts.OverrideSyncTTL)
	}
	git, err := gitcli.New(gitcli.Options{Env: opts.Git, Trace: opts.Trace.Git()})
	if err != nil {
		return nil, err
	}
	s := &Stores{
		layout:      opts.Layout,
		settings:    opts.Settings,
		overrideTTL: opts.OverrideSyncTTL,
		kind:        opts.Kind,
		env:         opts.Git,
		git:         git,
		trace:       opts.Trace,
		onWait:      opts.RateLimitWait,
		gitHub:      githost.GitHubOptions{Env: opts.GitHost, Trace: opts.Trace},
		host:        opts.Host,
		pid:         opts.PID,
		now:         opts.Now,
		rand:        opts.Rand,
		migrations:  stateMigrations(),
		release:     (*filelock.Lock).Release,
		sleep:       sleep,
		wrapDriver:  func(d githost.Driver) githost.Driver { return d },
		headWait:    githost.RequestTimeout,
		rebaseStep:  func() {},
		opened:      func() {},
		checkIndex:  docindex.Check,
	}
	if s.now == nil {
		s.now = time.Now
	}
	if s.rand == nil {
		s.rand = rand.Reader
	}
	return s, nil
}

// join returns err and other as one error, and either alone unwrapped.
func join(err, other error) error {
	switch {
	case other == nil:
		return err
	case err == nil:
		return other
	}
	return errors.Join(err, other)
}

func sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}
