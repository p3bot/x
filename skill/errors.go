package skill

import (
	"errors"
	"fmt"
	"io/fs"
	"slices"

	"github.com/p3bot/x/skill/catalog"
)

// Sentinels for the coded errors this package returns, matched with
// errors.Is. Each coded error also carries a canonical payload code and a fix
// through the method set clikit's fault package reads.
var (
	// ErrUnknownAgent is a named agent the catalog does not know. Code
	// AGENT_UNKNOWN; the valid values are the ids of the catalog agents with a
	// skills concept.
	ErrUnknownAgent = errors.New("unknown agent")
	// ErrNoSkillsConcept is a named agent with no skills roots in the
	// catalog. Code NO_SKILLS_CONCEPT.
	ErrNoSkillsConcept = errors.New("agent has no skills concept")
	// ErrNoSkillsRoot is a location whose home or working directory is unknown,
	// a target with no skills root at the location, or a root that refuses
	// writes. Code NO_SKILLS_ROOT.
	ErrNoSkillsRoot = errors.New("no writable skills root")
	// ErrNoAgents is an empty default set for install: no installed agent has a
	// skills concept. Code NO_AGENTS.
	ErrNoAgents = errors.New("no installed agents with a skills concept")
	// ErrForeignCopy is a copy at a skills root that the skill does not own,
	// which install refuses to replace. Code CONFLICT.
	ErrForeignCopy = errors.New("existing copy is not this skill")
	// ErrNoAccess is a skill directory or SKILL.md that the system refuses to
	// read or remove, so whether a copy is there, or whose it is, may be
	// unknown. Code PERMISSION_DENIED.
	ErrNoAccess = errors.New("no access to a skill directory")
)

// joinErrors returns nil for no errors, a lone error as it is, and several
// joined.
func joinErrors(errs []error) error {
	if len(errs) == 1 {
		return errs[0]
	}
	return errors.Join(errs...)
}

// Canonical payload codes, from the p3bot CLI code table.
const (
	codeAgentUnknown    = "AGENT_UNKNOWN"
	codeNoSkillsConcept = "NO_SKILLS_CONCEPT"
	codeNoSkillsRoot    = "NO_SKILLS_ROOT"
	codeNoAgents        = "NO_AGENTS"
	codeConflict        = "CONFLICT"
	codeNoAccess        = "PERMISSION_DENIED"
)

const (
	conflictFix = "inspect the copy named in the message, remove it if unwanted, and rerun"
	noAccessFix = "give your user access to each path named in the message and the directories above it, then rerun"
)

// operation names the skill subcommand a call serves, for fixes that repeat it.
type operation string

const (
	opInstall   operation = "install"
	opUninstall operation = "uninstall"
)

// codedError implements the coded-error interfaces of clikit/fault
// structurally, so this package never imports fault. Exit codes come from the
// canonical table, so it has no ExitCode method.
type codedError struct {
	sentinel error
	code     string
	message  string
	fix      string
	valid    []string
	cause    error
}

func (e *codedError) Error() string         { return e.message }
func (e *codedError) Code() string          { return e.code }
func (e *codedError) Fix() string           { return e.fix }
func (e *codedError) ValidValues() []string { return slices.Clone(e.valid) }

func (e *codedError) Unwrap() []error {
	if e.cause == nil {
		return []error{e.sentinel}
	}
	return []error{e.sentinel, e.cause}
}

// manualFix installs by hand, which needs neither the catalog nor a root this
// package could resolve.
func (s Skill) manualFix() string {
	return s.id + " skill > <agent-skills-dir>/" + s.id + "/" + FileName
}

func (s Skill) errUnknownAgent(op operation, id string) error {
	// Valid values are the ids agent selection accepts, not every catalog id.
	var known []string
	for _, a := range catalog.Agents() {
		if hasSkillsConcept(a) {
			known = append(known, a.ID)
		}
	}
	return &codedError{
		sentinel: ErrUnknownAgent,
		code:     codeAgentUnknown,
		message:  fmt.Sprintf("unknown agent %q", id),
		fix:      fmt.Sprintf("%s skill %s <agent>", s.id, op),
		valid:    known,
	}
}

func (s Skill) errNoSkillsConcept(id string) error {
	return &codedError{
		sentinel: ErrNoSkillsConcept,
		code:     codeNoSkillsConcept,
		message:  fmt.Sprintf("agent %q has no skills concept", id),
		fix:      s.manualFix(),
	}
}

func (s Skill) errNoSkillsRoot(message string, cause error) error {
	return &codedError{
		sentinel: ErrNoSkillsRoot,
		code:     codeNoSkillsRoot,
		message:  message,
		fix:      s.manualFix(),
		cause:    cause,
	}
}

func errNoBaseDir(loc Location, name, dir, fix string, cause error) error {
	message := fmt.Sprintf("%v skills roots need an absolute %s directory, got %q", loc, name, dir)
	if cause != nil {
		message += ": " + cause.Error()
	}
	return &codedError{
		sentinel: ErrNoSkillsRoot,
		code:     codeNoSkillsRoot,
		message:  message,
		fix:      fix,
		cause:    cause,
	}
}

func (s Skill) errNoAgents() error {
	return &codedError{
		sentinel: ErrNoAgents,
		code:     codeNoAgents,
		message:  "no installed agents with a skills concept",
		fix:      s.manualFix(),
	}
}

func errForeignCopy(path, reason string) error {
	return &codedError{
		sentinel: ErrForeignCopy,
		code:     codeConflict,
		message:  fmt.Sprintf("foreign copy at %s: %s", path, reason),
		fix:      conflictFix,
	}
}

// accessErr makes a permission failure ErrNoAccess and returns any other error
// unchanged.
func accessErr(err error) error {
	if !errors.Is(err, fs.ErrPermission) {
		return err
	}
	return &codedError{
		sentinel: ErrNoAccess,
		code:     codeNoAccess,
		message:  "no access to a skill directory: " + err.Error(),
		fix:      noAccessFix,
		cause:    err,
	}
}
