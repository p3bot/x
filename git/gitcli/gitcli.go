// Package gitcli runs the git CLI for every x package, isolated from the
// user's git configuration.
//
// A run never reads the user's global or system config, attributes, or
// excludes, and never inherits git, proxy, or certificate variables from the
// process: proxies, certificates, and commit identity reach git only as
// values a caller passes, and so do the credentials gitcli controls, as
// config entries and network values. A credential travels as a config entry
// in the environment, never on the command line. GlobalIdentity and
// GlobalHTTPSettings are the only reads of the user's real global config.
//
// On unix a run has HOME at the null device, so ~/.netrc is not read. ssh
// still uses the account's ~/.ssh and the inherited agent socket. On Windows
// HOME is kept, so the user's netrc file is still read there.
//
// git's messages are always English, whatever the user's locale, so a caller
// can classify a failure by its stderr.
//
// On unix each git leads a process group and session of its own. A run that
// is cancelled, that fails, or that leaves a child holding its output ends
// with the whole group killed, so a remote helper never outlives it. git and
// ssh therefore cannot prompt on the terminal, as they are not in its
// foreground group. On Windows the standard library has no equivalent: only
// git itself is killed, and a helper it started may run on.
//
// git 2.31 or later is required. A missing or older git fails every run with
// GIT_UNAVAILABLE.
package gitcli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

// Env is the process state gitcli reads. The zero Env is hermetic: an empty
// environment in which git is never found.
type Env struct {
	// Environ is the environment a git child starts from, as os.Environ
	// returns it, before gitcli strips and sets its variables.
	Environ []string
	// LookPath finds the git binary, as exec.LookPath does. Nil finds
	// nothing.
	LookPath func(file string) (string, error)
}

// ProcessEnv returns the Env of the running process.
func ProcessEnv() Env {
	return Env{Environ: os.Environ(), LookPath: exec.LookPath}
}

// ConfigEntry is a git config key and value delivered to git through
// GIT_CONFIG_COUNT, so it never appears in the argument list. A credential
// arrives as an http.extraHeader entry.
type ConfigEntry struct {
	Key   string
	Value string
}

// Network holds the network environment git runs with. An empty field is
// unset: no proxy variable or CA bundle reaches git unless named here.
type Network struct {
	HTTPProxy  string // http_proxy and HTTP_PROXY
	HTTPSProxy string // https_proxy and HTTPS_PROXY
	AllProxy   string // all_proxy and ALL_PROXY
	NoProxy    string // no_proxy and NO_PROXY
	SSLCAInfo  string // GIT_SSL_CAINFO, the CA bundle git verifies hosts against
}

// Options configures a Git.
type Options struct {
	Env     Env
	Network Network
	// Config entries apply to every run, after gitcli's own entries, so an
	// entry here overrides them. On unix a ~ in a value expands under the
	// null HOME of a run, so give paths in full.
	Config []ConfigEntry
	// Trace, when set, receives an Event after each git invocation, from
	// the goroutine that ran it.
	Trace func(Event)
}

// Git runs git with fixed options. It is safe for concurrent use.
type Git struct {
	path    string
	lookErr error
	base    []string
	// configGlobal is the inherited GIT_CONFIG_GLOBAL entry, for the reads
	// of the user's global config only.
	configGlobal string
	config       []ConfigEntry
	network      Network
	trace        func(Event)
}

// New returns a Git for opts. It looks git up once; a git that is missing is
// reported by the first run, as GIT_UNAVAILABLE, not by New. New fails only
// on a config entry git cannot receive.
func New(opts Options) (*Git, error) {
	for _, e := range opts.Config {
		if err := e.validate(); err != nil {
			return nil, err
		}
	}
	g := &Git{
		base:         strippedEnviron(opts.Env.Environ),
		configGlobal: inheritedConfigGlobal(opts.Env.Environ),
		config:       append(isolationConfig(), opts.Config...),
		network:      opts.Network,
		trace:        opts.Trace,
	}
	if opts.Env.LookPath == nil {
		g.lookErr = errors.New("no git lookup in the environment")
	} else {
		g.path, g.lookErr = opts.Env.LookPath("git")
	}
	return g, nil
}

func (e ConfigEntry) validate() error {
	switch {
	case !strings.Contains(e.Key, "."):
		return fmt.Errorf("gitcli: config key %q has no section", e.Key)
	case strings.ContainsAny(e.Key, "\x00\n"):
		return fmt.Errorf("gitcli: config key %q holds a NUL or newline", e.Key)
	case strings.ContainsRune(e.Value, 0):
		return fmt.Errorf("gitcli: config %s value holds a NUL", e.Key)
	}
	return nil
}

// Signature is a commit author or committer. A zero When leaves the date to
// git; any other When must not precede the Unix epoch.
type Signature struct {
	Name  string
	Email string
	When  time.Time
}

// Validate reports whether git can record s.
func (s Signature) Validate() error {
	if s.Name == "" || s.Email == "" {
		return errors.New("needs a name and an email")
	}
	if strings.ContainsAny(s.Name+s.Email, "<>\n\x00") {
		return errors.New("name or email holds <, >, a newline, or NUL")
	}
	if !s.When.IsZero() && s.When.Unix() < 0 {
		return errors.New("date is before 1970, which git cannot record")
	}
	return nil
}

func (s *Signature) validate(role string) error {
	if s == nil {
		return nil
	}
	if err := s.Validate(); err != nil {
		return fmt.Errorf("gitcli: %s %w", role, err)
	}
	return nil
}

// Command is one git invocation.
type Command struct {
	// Dir is the working directory. It is required, so git never discovers
	// a repository from the process's working directory by accident.
	Dir string
	// Args follow "git"; Args[0] is the subcommand.
	Args []string
	// Stdin, when set, is git's standard input.
	Stdin io.Reader
	// Author and Committer, when set, are the commit identity. Nil leaves
	// the identity unset, so a git that needs one fails.
	Author    *Signature
	Committer *Signature
	// IndexFile, when set, is the absolute path of the index this run uses in
	// place of the repository's own.
	IndexFile string
	// Config entries apply to this run, after the Git's own, so an entry here
	// overrides them.
	Config []ConfigEntry
}

// stderrLimit bounds the stderr an ExitError keeps.
const stderrLimit = 64 << 10

// waitDelay bounds the wait for git's children, such as a remote helper, to
// release its output after git exits or is killed on cancellation.
const waitDelay = 2 * time.Second

// ExitError is a git run that exited non-zero.
type ExitError struct {
	Args     []string
	ExitCode int
	// Stderr is git's standard error, trimmed, and cut at 64 KiB.
	Stderr string
}

func (e *ExitError) Error() string {
	sub := "git"
	if len(e.Args) > 0 {
		sub = "git " + e.Args[0]
	}
	msg := fmt.Sprintf("%s: exit status %d", sub, e.ExitCode)
	if line, _, _ := strings.Cut(e.Stderr, "\n"); line != "" {
		msg += ": " + line
	}
	return msg
}

// Run runs cmd and returns its standard output. A git that exits non-zero
// returns an *ExitError, a git that is missing or older than 2.31 returns
// GIT_UNAVAILABLE, a missing cmd.Dir returns an error that names it and matches
// fs.ErrNotExist, and a cancelled ctx kills git, on unix with every process in
// its group, and returns an error matching ctx.Err().
func (g *Git) Run(ctx context.Context, cmd Command) ([]byte, error) {
	if cmd.Dir == "" {
		return nil, errors.New("gitcli: a command needs a working directory")
	}
	if len(cmd.Args) == 0 {
		return nil, errors.New("gitcli: a command needs a subcommand")
	}
	if err := cmd.Author.validate("author"); err != nil {
		return nil, err
	}
	if err := cmd.Committer.validate("committer"); err != nil {
		return nil, err
	}
	if cmd.IndexFile != "" && !filepath.IsAbs(cmd.IndexFile) {
		return nil, fmt.Errorf("gitcli: index file %q is not an absolute path", cmd.IndexFile)
	}
	for _, e := range cmd.Config {
		if err := e.validate(); err != nil {
			return nil, err
		}
	}
	if _, err := g.CheckVersion(ctx); err != nil {
		return nil, err
	}
	config := slices.Concat(g.config, cmd.Config)
	env := g.isolatedEnv(config, cmd.Author, cmd.Committer)
	if cmd.IndexFile != "" {
		env = append(env, "GIT_INDEX_FILE="+cmd.IndexFile)
	}
	return g.exec(ctx, invocation{dir: cmd.Dir, args: cmd.Args, stdin: cmd.Stdin, env: env, config: config})
}

type invocation struct {
	dir    string
	args   []string
	stdin  io.Reader
	env    []string
	config []ConfigEntry // traced, already in env
}

func (g *Git) exec(ctx context.Context, inv invocation) ([]byte, error) {
	var stdout bytes.Buffer
	stderr := limitedBuffer{limit: stderrLimit}
	c := exec.CommandContext(ctx, g.path, inv.args...)
	c.Dir = inv.dir
	c.Env = inv.env
	c.Stdin = inv.stdin
	c.Stdout = &stdout
	c.Stderr = &stderr
	c.WaitDelay = waitDelay
	ownGroup(c)
	var killed atomic.Bool
	c.Cancel = func() error {
		// git goes before its group, or it could report a helper's death as a
		// failure of its own.
		err := c.Process.Kill()
		if err == nil {
			killed.Store(true)
		}
		killGroup(c.Process.Pid)
		return err
	}

	start := time.Now()
	err := c.Run()
	exitCode := -1
	// Only a kill that landed means ctx ended the run: exec reports a killed
	// git and one that ended by itself alike.
	var cancelled, succeeded bool
	if c.ProcessState != nil {
		exitCode = c.ProcessState.ExitCode()
		cancelled = killed.Load() && endedByKill(c.ProcessState)
		succeeded = c.ProcessState.Success()
		if err != nil {
			killGroup(c.ProcessState.Pid())
		}
	}
	g.emit(Event{
		Args:     redactArgs(inv.args),
		Dir:      inv.dir,
		Config:   redact(inv.config),
		Start:    start,
		Duration: time.Since(start),
		ExitCode: exitCode,
	})

	switch {
	// ErrWaitDelay with a successful exit is a child of git still holding its
	// output: git's own exit status decides. stdout holds what was read until
	// the pipes closed, all of git's output; the child's later writes are lost.
	// A kill that found git already finished leaves its result standing too.
	case err == nil, succeeded && (errors.Is(err, exec.ErrWaitDelay) || killed.Load()):
		return stdout.Bytes(), nil
	case cancelled, c.Process == nil && ctx.Err() != nil:
		return nil, fmt.Errorf("git %s: %w", inv.args[0], ctx.Err())
	case c.Process == nil && inv.dir != "":
		// With SysProcAttr set, os.StartProcess blames git for a missing directory.
		_, statErr := os.Stat(inv.dir)
		if missing, ok := errors.AsType[*os.PathError](statErr); ok {
			missing.Op = "chdir"
			err = missing
		}
	}
	if _, ok := errors.AsType[*exec.ExitError](err); ok && exitCode >= 0 {
		return nil, &ExitError{
			Args:     append([]string(nil), inv.args...),
			ExitCode: exitCode,
			Stderr:   strings.TrimSpace(stderr.String()),
		}
	}
	return nil, fmt.Errorf("git %s: %w", inv.args[0], err)
}

// limitedBuffer keeps the first limit bytes written and discards the rest,
// reporting every write as complete so git never blocks on stderr.
type limitedBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	room := max(b.limit-b.buf.Len(), 0)
	if len(p) > room {
		b.truncated = true
	}
	b.buf.Write(p[:min(len(p), room)])
	return len(p), nil
}

// String returns the kept bytes. When the limit cut a character in two, its
// leading bytes are dropped; git's own bytes are otherwise left as written.
func (b *limitedBuffer) String() string {
	kept := b.buf.Bytes()
	if b.truncated {
		for i := len(kept) - 1; i >= 0 && i >= len(kept)-utf8.UTFMax; i-- {
			if utf8.RuneStart(kept[i]) {
				if !utf8.FullRune(kept[i:]) {
					kept = kept[:i]
				}
				break
			}
		}
	}
	return string(kept)
}
