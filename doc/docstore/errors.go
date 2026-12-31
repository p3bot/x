package docstore

import (
	"errors"
	"fmt"
	"path/filepath"
	"strconv"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/doc/internal/access"
)

// Domain codes raised by docstore.
var (
	// CodeNoStore: no directory at the root of the repository holds a store, or may
	// hold a broken one.
	CodeNoStore = fault.MustDomain("NO_STORE", fault.ExitNotFound)
	// CodeCheckedOut: a checkout on this machine is in the way.
	CodeCheckedOut = fault.MustDomain("CHECKED_OUT", fault.ExitConflict)
	// CodeUpgradeRequired: a newer version of this module wrote the machine's
	// state, which this one must not read or write.
	CodeUpgradeRequired = fault.MustDomain("UPGRADE_REQUIRED", fault.ExitConfig)
	// CodeStateUnwritable: this user cannot write a path in the state directory
	// that every read writes.
	CodeStateUnwritable = fault.MustDomain("STATE_UNWRITABLE", fault.ExitConfig)
	// CodeAgentRootUnwritable: this user cannot write where checkouts, or the
	// files copied out for reading, are kept.
	CodeAgentRootUnwritable = fault.MustDomain("AGENT_ROOT_UNWRITABLE", fault.ExitConfig)
	// CodeWrongKind: a store, a document, or a lock is of another kind than the
	// tool's. Its cause is a *WrongKindError.
	CodeWrongKind = fault.MustDomain("WRONG_KIND", fault.ExitUsage)
	// CodeKindMismatch: a store's kind has the name of the tool's own and another
	// extension or syntax. No operation on its documents is served.
	CodeKindMismatch = fault.MustDomain("KIND_MISMATCH", fault.ExitConfig)
	// CodeStoreUnreadable: git cannot read the store's repository on this
	// machine, or its content is in neither that nor its host's. No read that
	// covers the store is served.
	CodeStoreUnreadable = fault.MustDomain("STORE_UNREADABLE", fault.ExitConfig)
	// CodeStoreConfigMissing: the store's directory has no config.cue that is the
	// store's: it is missing, or is that of a store of another name. No operation on
	// the store's content is served, so that no other store's files are taken for its
	// own.
	CodeStoreConfigMissing = fault.MustDomain("STORE_CONFIG_MISSING", fault.ExitConfig)
	// CodeStoreConfigInvalid: the store's config.cue does not decode, or is
	// newer than this module. Reads are served while its kind can be read.
	CodeStoreConfigInvalid = fault.MustDomain("STORE_CONFIG_INVALID", fault.ExitConfig)
	// CodeConfigRejected: a checked-out config.cue is not valid, so its checkin
	// is refused. The store's committed config is unaffected, and the checkout
	// is kept for its holder to correct and check in again.
	CodeConfigRejected = fault.MustDomain("CONFIG_REJECTED", fault.ExitUsage)
	// CodeReadOnly: the document's policy, or this machine's setting for the
	// store, refuses the write.
	CodeReadOnly = fault.MustDomain("READONLY", fault.ExitPermission)
	// CodeNameTaken: another document in the directory, or another attachment
	// in the checkout, has the name.
	CodeNameTaken = fault.MustDomain("NAME_TAKEN", fault.ExitConflict)
	// CodeDeletedAtHead: the checked-out document is gone from the head.
	CodeDeletedAtHead = fault.MustDomain("DELETED_AT_HEAD", fault.ExitConflict)
	// CodeSchemaInvalid: the row to write fails the schema at the head.
	CodeSchemaInvalid = fault.MustDomain("SCHEMA_INVALID", fault.ExitConflict)
	// CodeRebased: the head changed what the checkin writes. The checkout now
	// holds both changes, and nothing was committed.
	CodeRebased = fault.MustDomain("REBASED", fault.ExitConflict)
	// CodeConflicted is CodeRebased where some changes could not be combined.
	CodeConflicted = fault.MustDomain("CONFLICTED", fault.ExitConflict)
	// CodeContended: other writers moved the branch on every attempt.
	CodeContended = fault.MustDomain("CONTENDED", fault.ExitTransient)
	// CodeDocumentMissing: the checkout does not hold its document file.
	CodeDocumentMissing = fault.MustDomain("DOCUMENT_MISSING", fault.ExitUsage)
	// CodeDocumentEmpty: the document's text would become empty. Only a delete
	// removes a document's text.
	CodeDocumentEmpty = fault.MustDomain("DOCUMENT_EMPTY", fault.ExitUsage)
	// CodeInvalidFilename: a file in a checkout, or one to attach, has a name
	// the store cannot hold.
	CodeInvalidFilename = fault.MustDomain("INVALID_FILENAME", fault.ExitUsage)
	// CodeConflictMarkers: a file still holds the markers a rebase wrote.
	CodeConflictMarkers = fault.MustDomain("CONFLICT_MARKERS", fault.ExitUsage)
	// CodeInvalidValue: the schema refuses a metadata value.
	CodeInvalidValue = fault.MustDomain("INVALID_VALUE", fault.ExitUsage)
	// CodeRowConflict: the head and the write gave a metadata field different
	// values.
	CodeRowConflict = fault.MustDomain("ROW_CONFLICT", fault.ExitConflict)
	// CodeUnregistered: the document has no id, or was never committed.
	CodeUnregistered = fault.MustDomain("UNREGISTERED", fault.ExitConflict)
	// CodeTooLarge: an attachment is over the store's size cap.
	CodeTooLarge = fault.MustDomain("TOO_LARGE", fault.ExitUsage)
	// CodeRepoReplaced: a hosted store's address on its host holds another
	// repository than the one the store was registered from. Its reads are served
	// from the clone, and nothing is fetched from or written to that repository.
	// Only the user can say where the store's repository is now, so it is a
	// configuration error, which no retry clears.
	CodeRepoReplaced = fault.MustDomain("REPO_REPLACED", fault.ExitConfig)
	// CodeUnhealthy: at least one check of Doctor, or of its caller, is an error.
	CodeUnhealthy = fault.MustDomain("UNHEALTHY", fault.ExitFailure)
)

const upgradeFix = "upgrade this tool to its latest version, since a tool that shares its stores on this machine may already be newer"

func errUpgradeState(state, supported int) *fault.Error {
	return CodeUpgradeRequired.New(
		fmt.Sprintf("this machine's document store state, which its tools share, has format version %d, and this tool supports up to %d; a newer version of this tool or of another one wrote it", state, supported),
		upgradeFix,
	).WithDetails(
		[2]string{"state_version", strconv.Itoa(state)},
		[2]string{"supported_version", strconv.Itoa(supported)},
	)
}

func errUpgradeIndex(cause error) *fault.Error {
	return CodeUpgradeRequired.New("a newer version of this tool, or of another one that shares it, wrote this machine's document index", upgradeFix).WithCause(cause)
}

// inSandbox follows a request for write access to a path, since the user's own
// permissions can look correct while a sandbox refuses the write.
const inSandbox = ", and to allow writes to it in the sandbox if this tool runs in one"

func fixWritable(at string) string { return "ask the user to make " + at + " writable" + inSandbox }

// fixWritableUnder is fixWritable for a path that stops writes under dir, one of
// the Layout's directories. A path above dir means that dir is missing, so the
// fix asks for dir and never for access to a parent that others use.
func fixWritableUnder(dir, at string) string {
	if isAbove(at, dir) {
		return "ask the user to create " + dir + ", writable by this user" + inSandbox
	}
	return fixWritable(at)
}

// agentErr returns err, met in writing under dir in the agent root, as
// AGENT_ROOT_UNWRITABLE when this user cannot create files in dir, or when err
// is itself a refusal by the operating system, and otherwise unchanged.
func (s *Stores) agentErr(dir string, err error) error {
	if err == nil {
		return nil
	}
	root := s.layout.AgentRoot
	at := access.Existing(dir)
	cause := access.Dir(at)
	if writeRefused(cause) {
		return s.layout.errAgentRootUnwritable(at, at, cause).WithCause(err)
	}
	if !writeRefused(err) {
		return err
	}
	// Removing a directory needs its parent to be writable.
	for up := at; isAbove(root, up); {
		up = filepath.Dir(up)
		if cause := access.Dir(up); writeRefused(cause) {
			return s.layout.errAgentRootUnwritable(up, up, cause).WithCause(err)
		}
	}
	// A sandbox would refuse the next file too, so the fix names the whole root.
	return s.layout.errAgentRootUnwritable(at, access.Existing(root), err).WithCause(err)
}

// errAgentRootUnwritable is the error of a path at that this user cannot write,
// with mend as the path to make writable.
func (l Layout) errAgentRootUnwritable(at, mend string, cause error) *fault.Error {
	return CodeAgentRootUnwritable.New(
		fmt.Sprintf("this user cannot write files under %s, which the agent root needs: %v", at, cause),
		fixWritableUnder(l.AgentRoot, mend))
}

// orOtherRoot adds another agent root to the fix of AGENT_ROOT_UNWRITABLE. It is
// not for work on a checkout that exists, which another root would not hold.
func orOtherRoot(err error) error {
	if !hasCode(err, CodeAgentRootUnwritable) {
		return err
	}
	return recode(err, func(coded *fault.Error) *fault.Error {
		return coded.WithFix(coded.Fix() + ", or to set another agent root")
	})
}

// landed is the error of a write that is saved, as done says, when what follows
// it failed with err. An err with no code gets fix, so that no caller falls back
// to advice to repeat the write.
func landed(done string, err error, fix string) error {
	return fmt.Errorf("%s, but not cleanly: %w", done, coded(err, fix))
}

// coded returns err, as UNKNOWN with fix when it has no code.
func coded(err error, fix string) error {
	if _, ok := errors.AsType[codedError](err); ok {
		return err
	}
	return fault.CodeUnknown.New(err.Error(), fix).WithCause(err)
}

const fixSaved = "correct what the message names, and do not run the command again, since the change is saved"

// savedFix is the fix after a write to st that landed, when this machine could
// not be brought up to it.
func (v Vocabulary) savedFix(st Store) string {
	if !st.hosted() {
		return fixSaved
	}
	return fixSaved + "; then " + v.syncFix(st) + " to bring this machine up to it"
}

func isAbove(p, dir string) bool {
	rel, err := filepath.Rel(p, dir)
	return err == nil && rel != "." && filepath.IsLocal(rel)
}

func invalidArgument(message, fix string) *fault.Error {
	return fault.CodeInvalidArgument.New(message, fix)
}

// errForgotten is the error of a store that was forgotten after the
// operation read the registry.
func errForgotten(key string) *fault.Error {
	return fault.CodeNotFound.New(fmt.Sprintf("store %s was forgotten while the command ran", key),
		"ask the user whether the store is still needed, and to register it again if so")
}

func hasCode(err error, code fault.Code) bool {
	coded, ok := errors.AsType[codedError](err)
	return ok && coded.Code() == code.String()
}

type codedError interface {
	error
	fault.Coder
}

// amend returns err with the pairs added to the details of its coded error. A
// payload reads every field from the first coded error in the chain, so that
// error is copied with the pairs on it, never wrapped. An error with no code is
// returned unchanged.
func amend(err error, pairs ...[2]string) error {
	return recode(err, func(coded *fault.Error) *fault.Error {
		return coded.WithDetails(append(coded.Details(), pairs...)...)
	})
}

// withFix returns err with another fix on its coded error, as amend does.
func withFix(err error, fix string) error {
	return recode(err, func(coded *fault.Error) *fault.Error { return coded.WithFix(fix) })
}

// recode returns err with its coded error replaced by what change makes of it.
func recode(err error, change func(*fault.Error) *fault.Error) error {
	first, ok := errors.AsType[codedError](err)
	if !ok {
		return err
	}
	coded, ok := first.(*fault.Error)
	if !ok {
		return err
	}
	amended := change(coded)
	if err.Error() == coded.Error() {
		return amended
	}
	return &reworded{message: err.Error(), coded: amended, original: err}
}

// reworded is a coded error under a message of its own.
type reworded struct {
	message         string
	coded, original error
}

func (e *reworded) Error() string { return e.message }

// Unwrap puts the coded error first, where a payload finds it.
func (e *reworded) Unwrap() []error { return []error{e.coded, e.original} }
