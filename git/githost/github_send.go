package githost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/git/gitcli"
)

// commitHeaders are the headers of a commit object the Git Data API carries.
var commitHeaders = map[string]bool{"tree": true, "parent": true, "author": true, "committer": true}

// checkSendable refuses the commit c, parsed from the object raw, unless a
// commit create can carry all of it: the object written back out from the
// values of the request must be raw, byte for byte. Text that is not UTF-8 is
// refused too, as JSON replaces it after that comparison.
func checkSendable(c Commit, raw []byte) error {
	no := func(why string) error {
		return refused(fault.CodeUpstreamRejected,
			fmt.Sprintf("commit %s cannot be sent through the Git Data API: %s", c.ID, why))
	}
	headers, _, _ := bytes.Cut(raw, []byte("\n\n"))
	var extra []string
	for line := range strings.Lines(string(headers)) {
		key, _, _ := strings.Cut(strings.TrimSuffix(line, "\n"), " ")
		// A line that starts with a space continues the header above it.
		if key != "" && !commitHeaders[key] {
			extra = append(extra, key)
		}
	}
	if len(extra) > 0 {
		return no("the API cannot carry its header " + strings.Join(extra, ", "))
	}
	for _, text := range []string{c.Message, c.Author.Name, c.Author.Email, c.Committer.Name, c.Committer.Email} {
		if !utf8.ValidString(text) {
			return no("its message, a name, or an email is not valid UTF-8")
		}
	}
	var b bytes.Buffer
	fmt.Fprintf(&b, "tree %s\n", c.Tree)
	for _, p := range c.Parents {
		fmt.Fprintf(&b, "parent %s\n", p)
	}
	for _, sig := range []struct {
		role string
		s    Signature
	}{{"author", c.Author}, {"committer", c.Committer}} {
		// The date as the host reads it from the request.
		m := signatureBody(sig.s)
		when, err := time.Parse(time.RFC3339, m["date"])
		if err != nil {
			return no("its " + sig.role + " date cannot be written in RFC 3339")
		}
		fmt.Fprintf(&b, "%s %s <%s> %d %s\n", sig.role, m["name"], m["email"], when.Unix(), when.Format("-0700"))
	}
	b.WriteString("\n" + c.Message)
	if !bytes.Equal(b.Bytes(), raw) {
		return no("the API would store its author, committer, or layout differently")
	}
	return nil
}

// localRun runs git in the repository a Send comes from. Its failure is local:
// it reached no host.
func (g *GitHub) localRun(ctx context.Context, dir, stdin string, args ...string) ([]byte, error) {
	cmd := gitcli.Command{Dir: dir, Args: args}
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	out, err := g.local.Run(ctx, cmd)
	if _, ok := errors.AsType[coded](err); ok {
		return nil, &RefusedError{Err: err}
	}
	return out, notSent(err, true)
}

// heldCommits returns which of ids are commits the repository holds. An id it
// lacks, such as a lock commit that is only on the host, must reach git this
// way alone: in a partial clone any other lookup of it makes git fetch it,
// with no credential and inside a lock's time limit.
func (g *GitHub) heldCommits(ctx context.Context, dir string, ids []string) (map[string]bool, error) {
	// git reads the ids as it meets --stdin, so --ignore-missing is before it.
	out, err := g.localRun(ctx, dir, strings.Join(ids, "\n")+"\n",
		"rev-list", "--missing=print", "--ignore-missing", "--no-walk", "--stdin")
	if err != nil {
		return nil, err
	}
	held := make(map[string]bool, len(ids))
	for id := range strings.Lines(string(out)) {
		held[strings.TrimSuffix(id, "\n")] = true
	}
	return held, nil
}

// objectKinds returns the type of each id, all of which the repository holds.
func (g *GitHub) objectKinds(ctx context.Context, dir string, ids []string) (map[string]string, error) {
	kinds := make(map[string]string, len(ids))
	if len(ids) == 0 {
		return kinds, nil
	}
	out, err := g.localRun(ctx, dir, strings.Join(ids, "\n")+"\n", "cat-file", "--batch-check=%(objectname) %(objecttype)")
	if err != nil {
		return nil, err
	}
	for line := range strings.Lines(string(out)) {
		id, kind, _ := strings.Cut(strings.TrimSuffix(line, "\n"), " ")
		kinds[id] = kind
	}
	return kinds, nil
}

// heldID returns the id the host holds the local object id under, when the
// host has confirmed it.
func (g *GitHub) heldID(id string) (string, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	host, ok := g.held[id]
	return host, ok
}

// noteHeld records that the host holds the local object id under host.
func (g *GitHub) noteHeld(id, host string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.held == nil {
		g.held = map[string]string{}
	}
	g.held[id] = host
}

// forgetIfRejected drops the record of held objects when err is an
// UPSTREAM_REJECTED answer to a tree create, a commit create, or a ref update.
// That is how GitHub answers one naming an object it no longer holds, such as
// an unreferenced one it removed. It answers a repository rule the same way,
// and then the next send uploads again what it need not. Keeping a stale
// record instead would have every later send refused.
func (g *GitHub) forgetIfRejected(err error) {
	if _, ok := errors.AsType[*RefusedError](err); !ok {
		return
	}
	if c, ok := errors.AsType[coded](err); ok && c.Code() == fault.CodeUpstreamRejected.String() {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.held = nil
	}
}

// upload sends the commit and everything it needs that the host lacks:
// what is reachable from it and not from a commit the updates expect to be
// there, nor already confirmed by the host. Each commit costs one tree request
// at most. It returns the id the host holds the commit under.
//
// An object the repository lacks is one the host holds, as the repository is
// then a partial clone of it. It is left out, and never fetched to find out.
//
// A commit the API cannot carry unchanged, or a changed path that is not UTF-8,
// is refused before any request. A blob or tree the host stores under
// another id than git computed is a refusal, since the content is then not
// what was built. A commit under another id is returned, not refused: what was
// sent is what was built, so the difference is the host's.
func (g *GitHub) upload(ctx context.Context, send Send, updates []RefUpdate) (string, Usage, error) {
	var usage Usage
	var olds []string
	for _, u := range updates {
		if id := u.Old.ID(); id != "" {
			olds = append(olds, id)
		}
	}
	local, err := g.heldCommits(ctx, send.From, append([]string{send.Commit}, olds...))
	if err != nil {
		return "", usage, err
	}
	if !local[send.Commit] {
		return "", usage, notSent(fmt.Errorf("githost: %s does not hold commit %s", send.From, send.Commit), true)
	}
	exclude := []string{"--not"}
	for _, id := range olds {
		if local[id] {
			exclude = append(exclude, id)
		}
	}
	// list returns the objects rev-list reaches that the repository holds.
	list := func(extra ...string) ([]string, error) {
		args := append([]string{"rev-list", "--missing=print"}, extra...)
		args = append(append(args, send.Commit), exclude...)
		out, err := g.localRun(ctx, send.From, "", args...)
		if err != nil {
			return nil, err
		}
		var ids []string
		for line := range strings.Lines(string(out)) {
			id, _, _ := strings.Cut(strings.TrimSuffix(line, "\n"), " ")
			if !strings.HasPrefix(id, "?") { // a missing one
				ids = append(ids, id)
			}
		}
		return ids, nil
	}
	commits, err := list("--topo-order", "--reverse")
	if err != nil {
		return "", usage, err
	}
	if len(commits) == 0 {
		return send.Commit, usage, nil
	}
	all, err := list("--objects")
	if err != nil {
		return "", usage, err
	}
	kinds, err := g.objectKinds(ctx, send.From, all)
	if err != nil {
		return "", usage, err
	}
	var blobs []string
	for _, id := range all {
		if kinds[id] == "blob" {
			blobs = append(blobs, id)
		}
	}
	slices.Sort(blobs)

	// Commits are small, read together; a blob is read when it is sent, so no
	// more than one is held.
	records, err := g.localRun(ctx, send.From, strings.Join(commits, "\n")+"\n", "cat-file", "--batch")
	if err != nil {
		return "", usage, err
	}

	// Every commit and the changes to its tree are checked before the first
	// upload, so a send that cannot succeed makes no request.
	parsedCommits := make([]Commit, len(commits))
	trees := make([]*treeCreate, len(commits))
	for i, id := range commits {
		var rec gitcli.Object
		if rec, records, err = gitcli.NextObject(records); err != nil {
			return "", usage, notSent(err, true)
		}
		c, err := parseCommit(id, rec.Body)
		if err != nil {
			return "", usage, notSent(err, true)
		}
		if err := checkSendable(c, rec.Body); err != nil {
			return "", usage, err
		}
		parsedCommits[i] = c
		// A tree not among the new objects is in a commit the host already has.
		if kinds[c.Tree] == "tree" && c.Tree != emptyTreeID {
			if trees[i], err = g.treeCreate(ctx, send.From, c); err != nil {
				return "", usage, err
			}
		}
	}

	for _, id := range blobs {
		if _, ok := g.heldID(id); ok {
			continue
		}
		raw, err := g.localRun(ctx, send.From, "", "cat-file", "blob", id)
		if err != nil {
			return "", usage, err
		}
		got, u, err := g.postBlob(ctx, raw)
		usage.Requests += u.Requests
		usage.Writes += u.Writes
		if err != nil {
			return "", usage, err
		}
		if err := checkObjectID("blobs", id, got); err != nil {
			return "", usage, err
		}
		g.noteHeld(id, id)
	}

	held := make(map[string]string, len(commits))
	for i, c := range parsedCommits {
		if host, ok := g.heldID(c.ID); ok {
			held[c.ID] = host
			continue
		}
		if trees[i] != nil {
			if err := g.sendTree(ctx, c.Tree, trees[i], &usage); err != nil {
				return "", usage, err
			}
		}
		parents := make([]string, len(c.Parents))
		for i, p := range c.Parents {
			parents[i] = p
			if h, ok := held[p]; ok {
				parents[i] = h
			}
		}
		body, err := commitBody(c.Tree, parents, c.Message, c.Author, &c.Committer)
		if err != nil {
			return "", usage, err
		}
		hostID, u, err := g.postObject(ctx, "commits", body)
		g.forgetIfRejected(err)
		usage.Requests += u.Requests
		usage.Writes += u.Writes
		if err != nil {
			return "", usage, err
		}
		held[c.ID] = hostID
		g.noteHeld(c.ID, hostID)
	}
	return held[send.Commit], usage, nil
}

// treeChange is one entry of a tree create: a file, symlink, or submodule at a
// path from the root. A nil SHA deletes it, and with it a directory left empty.
type treeChange struct {
	Path string  `json:"path"`
	Mode string  `json:"mode"`
	Type string  `json:"type"`
	SHA  *string `json:"sha"`
}

// treeCreate is the body of a tree create: the changes from Base, or a whole
// tree when Base is empty.
type treeCreate struct {
	Base string       `json:"base_tree,omitempty"`
	Tree []treeChange `json:"tree"`
}

// treeCreate returns the request that creates the root tree of c, whatever the
// depth of its paths: the changes from the tree of c's first parent, which the
// host holds, as c's ancestors are sent before it. With no parent in the
// repository every entry is in it. A changed path that is not UTF-8 is refused,
// as JSON cannot carry it; one that c leaves as it is is not sent.
func (g *GitHub) treeCreate(ctx context.Context, dir string, c Commit) (*treeCreate, error) {
	req := &treeCreate{}
	from := emptyTreeID
	if len(c.Parents) > 0 {
		local, err := g.heldCommits(ctx, dir, c.Parents[:1])
		if err != nil {
			return nil, err
		}
		if local[c.Parents[0]] {
			out, err := g.localRun(ctx, dir, "", "rev-parse", "--verify", c.Parents[0]+"^{tree}")
			if err != nil {
				return nil, err
			}
			from = strings.TrimSpace(string(out))
		}
	}
	if from != emptyTreeID {
		req.Base = from
	}
	var err error
	if req.Tree, err = g.treeChanges(ctx, dir, from, c.Tree); err != nil {
		return nil, err
	}
	for _, change := range req.Tree {
		if !utf8.ValidString(change.Path) {
			return nil, &RefusedError{Err: fault.CodeUpstreamRejected.New(
				fmt.Sprintf("commit %s changes the path %q, which is not valid UTF-8 and so cannot be sent through the Git Data API", c.ID, change.Path),
				"Ask the user to rename that path with git to a name in valid UTF-8 and push the rename, as a git push can carry any name; then run the command again")}
		}
	}
	return req, nil
}

// sendTree creates the tree id with req, unless the host holds it, and fails
// with UPSTREAM_REJECTED unless the host returns the id git computed.
func (g *GitHub) sendTree(ctx context.Context, id string, req *treeCreate, usage *Usage) error {
	if _, ok := g.heldID(id); ok {
		return nil
	}
	body, err := json.Marshal(req)
	if err != nil {
		return err
	}
	got, u, err := g.postObject(ctx, "trees", body)
	usage.Requests += u.Requests
	usage.Writes += u.Writes
	g.forgetIfRejected(err)
	if err != nil {
		return err
	}
	if err := checkObjectID("trees", id, got); err != nil {
		return err
	}
	g.noteHeld(id, id)
	return nil
}

// treeChanges returns what turns the tree from into the tree to. It compares
// the trees alone and reads no blob, which a blobless clone may lack.
func (g *GitHub) treeChanges(ctx context.Context, dir, from, to string) ([]treeChange, error) {
	out, err := g.localRun(ctx, dir, "", "diff-tree", "-r", "-z", "--raw", "--no-abbrev", "--no-renames", from, to)
	if err != nil {
		return nil, err
	}
	var changes []treeChange
	for len(out) > 0 {
		// ":<old mode> <new mode> <old id> <new id> <status>\0<path>\0"
		head, rest, ok := bytes.Cut(out, []byte{0})
		name, rest, hasName := bytes.Cut(rest, []byte{0})
		fields := strings.Fields(strings.TrimPrefix(string(head), ":"))
		if !ok || !hasName || len(fields) != 5 {
			return nil, notSent(fmt.Errorf("githost: malformed tree difference %q", head), true)
		}
		change := treeChange{Path: string(name), Mode: fields[1], Type: "blob", SHA: &fields[3]}
		if fields[4] == "D" {
			change.Mode, change.SHA = fields[0], nil
		}
		if change.Mode == "160000" {
			change.Type = "commit"
		}
		changes = append(changes, change)
		out = rest
	}
	return changes, nil
}

func checkObjectID(kind, want, got string) error {
	if got != want {
		return refused(fault.CodeUpstreamRejected,
			fmt.Sprintf("GitHub stored %s %s as %s, so the content is not what was built", strings.TrimSuffix(kind, "s"), want, got))
	}
	return nil
}
