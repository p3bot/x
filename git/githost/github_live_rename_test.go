package githost_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/p3bot/x/git/githost"
)

// liveRenameEnv names a repository, as owner/repo, that TestGitHubLiveRename
// renames for the run and back. It needs a token with admin on the repository.
// Without it the run is skipped, whether or not GITHOST_LIVE_REPO is set, as
// a rename is seen by everyone who uses the repository.
const liveRenameEnv = "GITHOST_LIVE_RENAME_REPO"

// A repository renamed on GitHub keeps its id, and a driver at its old address
// reads its new owner and name.
func TestGitHubLiveRename(t *testing.T) {
	spec := os.Getenv(liveRenameEnv)
	if spec == "" {
		t.Skipf("set %s=owner/repo to rename a repository on GitHub", liveRenameEnv)
	}
	owner, repo, ok := strings.Cut(spec, "/")
	if !ok {
		t.Fatalf("%s=%q is not owner/repo", liveRenameEnv, spec)
	}
	ctx := t.Context()
	host := githost.New(liveDriver(t, owner, repo))
	before, err := host.RepoInfo(ctx)
	if err != nil {
		t.Fatal(err)
	}
	renamed := before.Name + "-live-" + strings.ToLower(rand.Text()[:8])
	if err := renameRepo(ctx, before.Owner, before.Name, renamed); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// The test's own context ends before its cleanups run.
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := renameRepo(ctx, before.Owner, renamed, before.Name); err != nil {
			t.Errorf("rename %s/%s back to %s: %v", before.Owner, renamed, before.Name, err)
		}
	})

	// GitHub may answer at the old address for a moment before it redirects.
	var after githost.RepoInfo
	for deadline := time.Now().Add(30 * time.Second); ; {
		after, err = host.RepoInfo(ctx)
		if (err == nil && after.Name == renamed) || time.Now().After(deadline) {
			break
		}
		time.Sleep(2 * time.Second)
	}
	if err != nil || after.ID != before.ID || after.Owner != before.Owner || after.Name != renamed {
		t.Errorf("info at the old address = %+v, %v; want id %s at %s/%s", after, err, before.ID, before.Owner, renamed)
	}
}

// renameRepo renames the repository owner/from to to.
func renameRepo(ctx context.Context, owner, from, to string) error {
	env := githost.ProcessEnv()
	token, err := env.GitHubToken(ctx)
	if err != nil {
		return err
	}
	client, err := env.HTTPClient()
	if err != nil {
		return err
	}
	body, err := json.Marshal(map[string]string{"name": to})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch,
		githost.DefaultGitHubAPIURL+"/repos/"+owner+"/"+from, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	reply, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if closeErr := resp.Body.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("rename %s/%s to %s: %s: %s", owner, from, to, resp.Status, bytes.TrimSpace(reply))
	}
	return nil
}
