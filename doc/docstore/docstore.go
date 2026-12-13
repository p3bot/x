// Package docstore keeps document stores on one machine: the registry of
// stores and their aliases, each store's git repository, the search index over
// them, and every read of a document. A store is the .docstore/ directory of
// one bare repository, and every read comes from git objects at a recorded
// commit, never from a working tree.
//
// Every consumer on one machine, kb and tk included, must use one Layout. A
// document has at most one live checkout per machine, and that holds only
// across processes that share one set of checkout claims.
//
// Results are data. Anything worth telling a user besides the result is a
// field of it, never text, and a failed operation that still has a result
// carries it with fault.WithResult. The commands an error's fix names come from
// the caller's Vocabulary.
package docstore

import (
	"crypto/rand"
	"errors"
	"io"
	"time"

	"github.com/p3bot/x/clikit/filelock"
	"github.com/p3bot/x/git/gitcli"
	"github.com/p3bot/x/git/githost"
)

// Options configures a Stores.
type Options struct {
	Layout   Layout
	Settings Settings
	// Git is the process state git runs with. Its zero value finds no git.
	Git gitcli.Env
	// Trace receives an event after each git invocation; nil is silent.
	Trace githost.Trace
	// Now is the clock; nil is time.Now.
	Now func() time.Time
	// Rand is the source of store keys; nil is crypto/rand.Reader.
	Rand io.Reader
}

// Stores is the document stores of one Layout. It holds no state between
// operations, so it is safe for concurrent use and beside other processes.
//
// Each operation's context bounds every wait inside it. Each first checks the
// Layout's state format, and fails with UPGRADE_REQUIRED, touching nothing,
// when a newer version of this module wrote it.
type Stores struct {
	layout     Layout
	settings   Settings
	env        gitcli.Env
	git        *gitcli.Git
	trace      githost.Trace
	now        func() time.Time
	rand       io.Reader
	migrations []migration
	// release is replaced only by tests, as a real release does not fail.
	release func(*filelock.Lock) error
}

// New returns the Stores of opts. It reads and creates nothing.
func New(opts Options) (*Stores, error) {
	if err := opts.Layout.validate(); err != nil {
		return nil, err
	}
	git, err := gitcli.New(gitcli.Options{Env: opts.Git, Trace: opts.Trace.Git()})
	if err != nil {
		return nil, err
	}
	s := &Stores{
		layout:     opts.Layout,
		settings:   opts.Settings,
		env:        opts.Git,
		git:        git,
		trace:      opts.Trace,
		now:        opts.Now,
		rand:       opts.Rand,
		migrations: stateMigrations(),
		release:    (*filelock.Lock).Release,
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
