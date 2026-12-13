package docstore

import (
	"errors"
	"fmt"
	"path/filepath"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/clikit/xdg"
)

// Layout is where docstore keeps a machine's stores. Every directory is an
// absolute path, created when first needed.
type Layout struct {
	// Config holds the registry of stores and aliases.
	Config string
	// Data holds the repositories.
	Data string
	// State holds the index, the lock files, and each store's records.
	State string
	// Cache is for data that can be rebuilt. Nothing is kept there yet.
	Cache string
	// AgentRoot holds what an agent opens itself: the files copied out of a
	// store.
	AgentRoot string
}

// DefaultLayout returns the Layout every p3bot tool shares: kb's XDG
// directories, and .agents/p3bot in the home directory as the agent root.
func DefaultLayout(env xdg.Env) (Layout, error) {
	dirs, err := xdg.New("kb", env)
	if err != nil {
		return Layout{}, err
	}
	var l Layout
	for _, tier := range []struct {
		dst *string
		dir func() (string, error)
	}{{&l.Config, dirs.Config}, {&l.Data, dirs.Data}, {&l.State, dirs.State}, {&l.Cache, dirs.Cache}} {
		if *tier.dst, err = tier.dir(); err != nil {
			return Layout{}, err
		}
	}
	home, err := homeDir(env)
	if err != nil {
		return Layout{}, fault.CodeConfigInvalid.New("cannot locate the agent root: "+err.Error(),
			"set the home directory environment variable to an absolute path").WithCause(err)
	}
	l.AgentRoot = filepath.Join(home, ".agents", "p3bot")
	return l, nil
}

func homeDir(env xdg.Env) (string, error) {
	if env.HomeDir == nil {
		return "", errors.New("home directory is unknown")
	}
	home, err := env.HomeDir()
	if err == nil && !filepath.IsAbs(home) {
		err = fmt.Errorf("home directory %q is not an absolute path", home)
	}
	return home, err
}

func (l Layout) validate() error {
	for _, d := range []struct{ name, path string }{
		{"config", l.Config}, {"data", l.Data}, {"state", l.State}, {"cache", l.Cache}, {"agent root", l.AgentRoot},
	} {
		if !filepath.IsAbs(d.path) {
			return fmt.Errorf("docstore: %s directory %q is not an absolute path", d.name, d.path)
		}
	}
	return nil
}

func (l Layout) registryFile() string { return filepath.Join(l.Config, "registry.cue") }

func (l Layout) reposDir() string { return filepath.Join(l.Data, "stores") }

func (l Layout) repoDir(key string) string { return filepath.Join(l.reposDir(), key) }

func (l Layout) versionFile() string { return filepath.Join(l.State, "version") }

func (l Layout) indexFile() string { return filepath.Join(l.State, "index.db") }

// locksDir is apart from the records, which forget removes: a lock file is
// never deleted.
func (l Layout) locksDir() string { return filepath.Join(l.State, "locks") }

func (l Layout) layoutLock() string { return filepath.Join(l.locksDir(), "layout.lock") }

// storeLock cannot name the Layout lock, since a store key ends in an id.
func (l Layout) storeLock(key string) string { return filepath.Join(l.locksDir(), key+".lock") }

// recordsDir holds every state record of one store.
func (l Layout) recordsDir(key string) string { return filepath.Join(l.State, "stores", key) }

// checkoutsDir holds one entry per checkout of the store, document or config,
// live or stale. While it holds any, the store cannot be forgotten.
func (l Layout) checkoutsDir(key string) string { return filepath.Join(l.recordsDir(key), "checkouts") }

func (l Layout) readsDir(key string) string { return filepath.Join(l.AgentRoot, "kb", "reads", key) }
