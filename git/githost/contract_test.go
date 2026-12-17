package githost_test

import (
	"testing"

	"github.com/p3bot/x/git/gitcli"
	"github.com/p3bot/x/git/githost"
	"github.com/p3bot/x/internal/gittest"
)

func TestMemoryContract(t *testing.T) {
	gittest.DriverContract(t, func(t *testing.T) gittest.ContractDriver {
		m := gittest.SeededMemory(t)
		return gittest.ContractDriver{
			Driver: m, Inject: m.InjectFault, Files: gittest.ContractFiles, DefaultBranch: gittest.Branch,
			SetPushRule: m.SetPushRule, DefaultBranchPush: githost.VerdictAllowed, AbsentBranchPush: githost.VerdictAllowed,
		}
	})
}

func TestLocalContract(t *testing.T) {
	gittest.Hermetic(t)
	gittest.DriverContract(t, func(t *testing.T) gittest.ContractDriver {
		return gittest.ContractDriver{
			Driver: gittest.SeededLocal(t, githost.LocalOptions{}), Files: gittest.ContractFiles, DefaultBranch: gittest.Branch,
			DefaultBranchPush: githost.VerdictAllowed, AbsentBranchPush: githost.VerdictAllowed,
		}
	})
}

func TestGitHubFakeContract(t *testing.T) {
	gittest.DriverContract(t, func(t *testing.T) gittest.ContractDriver {
		fake := gittest.SeededFakeGitHub(t)
		return gittest.ContractDriver{
			Driver: fake.Driver(nil), Inject: fake.Inject, Files: gittest.ContractFiles, DefaultBranch: gittest.Branch,
			DefaultBranchPush: githost.VerdictAllowed, AbsentBranchPush: githost.VerdictUnknown,
		}
	})
}

func newLocal(t *testing.T, dir string, opts githost.LocalOptions) *githost.Local {
	t.Helper()
	opts.Env = gitcli.ProcessEnv()
	l, err := githost.NewLocal(dir, opts)
	if err != nil {
		t.Fatal(err)
	}
	return l
}
