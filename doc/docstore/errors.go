package docstore

import (
	"fmt"
	"strconv"

	"github.com/p3bot/x/clikit/fault"
)

// Domain codes raised by docstore.
var (
	// CodeNoStore: the repository holds no .docstore/.
	CodeNoStore = fault.MustDomain("NO_STORE", fault.ExitNotFound)
	// CodeCheckedOut: a checkout on this machine is in the way.
	CodeCheckedOut = fault.MustDomain("CHECKED_OUT", fault.ExitConflict)
	// CodeUpgradeRequired: a newer version of this module wrote the machine's
	// state, which this one must not read or write.
	CodeUpgradeRequired = fault.MustDomain("UPGRADE_REQUIRED", fault.ExitConfig)
	// CodeStoreUnreadable: git cannot read the store's repository on this
	// machine. No read that covers the store is served.
	CodeStoreUnreadable = fault.MustDomain("STORE_UNREADABLE", fault.ExitConfig)
	// CodeStoreConfigMissing: the store has no config.cue. Reads are served.
	CodeStoreConfigMissing = fault.MustDomain("STORE_CONFIG_MISSING", fault.ExitConfig)
	// CodeStoreConfigInvalid: the store's config.cue does not decode, or is
	// newer than this module. Reads are served.
	CodeStoreConfigInvalid = fault.MustDomain("STORE_CONFIG_INVALID", fault.ExitConfig)
)

const upgradeFix = "upgrade this tool to the version that last ran on this machine, or a later one"

func errUpgradeState(state, supported int) *fault.Error {
	return CodeUpgradeRequired.New(
		fmt.Sprintf("this machine's document store state has format version %d, and this tool supports up to %d", state, supported),
		upgradeFix,
	).WithDetails(
		[2]string{"state_version", strconv.Itoa(state)},
		[2]string{"supported_version", strconv.Itoa(supported)},
	)
}

func errUpgradeIndex(cause error) *fault.Error {
	return CodeUpgradeRequired.New("a newer version of this tool wrote this machine's document index", upgradeFix).WithCause(cause)
}

func invalidArgument(message, fix string) *fault.Error {
	return fault.CodeInvalidArgument.New(message, fix)
}

// errUnregistered is the error of a store that was forgotten after the
// operation read the registry.
func errUnregistered(key string) *fault.Error {
	return fault.CodeNotFound.New(fmt.Sprintf("store %s was forgotten while the command ran", key), "run the command again")
}
