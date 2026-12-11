package githost_test

import (
	"testing"

	"github.com/p3bot/x/git/gitcli"
	"github.com/p3bot/x/git/githost"
	"github.com/p3bot/x/internal/gittest"
)

func TestMemoryContract(t *testing.T) {
	gittest.DriverContract(t, func(*testing.T) gittest.ContractDriver {
		m := githost.NewMemory(nil)
		return gittest.ContractDriver{Driver: m, Inject: m.InjectFault}
	})
}

func TestLocalContract(t *testing.T) {
	gittest.Hermetic(t)
	gittest.DriverContract(t, func(t *testing.T) gittest.ContractDriver {
		return gittest.ContractDriver{Driver: newLocal(t, gittest.EmptyBare(t), githost.LocalOptions{})}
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
