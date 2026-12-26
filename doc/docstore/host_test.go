package docstore

import (
	"testing"

	"github.com/p3bot/x/doc/docformat"
)

func TestDriverFor(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		backend Backend
		named   docformat.Driver
		want    docformat.Driver
	}{
		{BackendLocal, "", ""},
		{BackendLocal, docformat.DriverGitHubAPI, ""},
		{BackendGitHub, "", docformat.DriverGitHubAPI},
		{BackendGitHub, docformat.DriverGitHubAPI, docformat.DriverGitHubAPI},
		{BackendGitLab, "", ""},
	} {
		if got := driverFor(tc.backend, tc.named); got != tc.want {
			t.Errorf("driverFor(%s, %q) = %q, want %q", tc.backend, tc.named, got, tc.want)
		}
	}
}
