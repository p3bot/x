package githost

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/p3bot/x/git/gitcli"
)

// Local is a bare repository on this machine, driven through gitcli. Its
// clock is the local clock and it dates commits itself.
type Local struct {
	dir            string
	git            *gitcli.Git
	now            func() time.Time
	requestTimeout time.Duration
}

// LocalOptions configures a Local.
type LocalOptions struct {
	Env   gitcli.Env
	Trace Trace
	// Now is the host clock; nil is time.Now.
	Now func() time.Time
}

// NewLocal returns a driver over the bare repository at the absolute path
// dir. It touches nothing; a missing repository fails the first request.
func NewLocal(dir string, opts LocalOptions) (*Local, error) {
	if !filepath.IsAbs(dir) {
		return nil, fmt.Errorf("githost: local repository %q is not an absolute path", dir)
	}
	var trace func(gitcli.Event)
	if opts.Trace != nil {
		trace = func(e gitcli.Event) {
			opts.Trace(Event{Name: "git " + e.Args[0], Start: e.Start, Duration: e.Duration, Git: &e})
		}
	}
	g, err := gitcli.New(gitcli.Options{
		Env: opts.Env,
		// A sent commit is fetched by id with no ref on it yet, which only
		// protocol v2 permits.
		Config: []gitcli.ConfigEntry{{Key: "protocol.version", Value: "2"}},
		Trace:  trace,
	})
	if err != nil {
		return nil, err
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	return &Local{dir: dir, git: g, now: now, requestTimeout: RequestTimeout}, nil
}

// run runs git in dir, bounded by RequestTimeout.
func (l *Local) run(ctx context.Context, dir string, stdin io.Reader, author, committer *Signature, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, l.requestTimeout)
	defer cancel()
	return l.runUnbounded(ctx, dir, stdin, author, committer, args...)
}

// runUnbounded runs git in dir until ctx ends. A git that is unavailable is
// a refusal: it never ran, so nothing was written.
func (l *Local) runUnbounded(ctx context.Context, dir string, stdin io.Reader, author, committer *Signature, args ...string) ([]byte, error) {
	out, err := l.git.Run(ctx, gitcli.Command{Dir: dir, Args: args, Stdin: stdin, Author: author, Committer: committer})
	if _, ok := errors.AsType[coded](err); ok {
		return nil, &RefusedError{Err: err}
	}
	return out, err
}

func (l *Local) read(ctx context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	return l.run(ctx, l.dir, stdin, nil, nil, args...)
}

const refFormat = "--format=%(objectname) %(refname)"

// forEachRef lists the refs that git's for-each-ref patterns match: an
// exact name, or a name and the refs below it.
func (l *Local) forEachRef(ctx context.Context, patterns ...string) ([]Ref, error) {
	out, err := l.read(ctx, nil, append([]string{"for-each-ref", "--sort=refname", refFormat}, patterns...)...)
	if err != nil {
		return nil, err
	}
	var refs []Ref
	for line := range strings.Lines(string(out)) {
		id, name, ok := strings.Cut(strings.TrimSuffix(line, "\n"), " ")
		if !ok {
			return nil, fmt.Errorf("githost: for-each-ref printed %q", line)
		}
		refs = append(refs, Ref{Name: name, ID: id})
	}
	return refs, nil
}

// ReadRefs implements Driver.
func (l *Local) ReadRefs(ctx context.Context, names []string) (map[string]RefValue, Usage, error) {
	refs, err := l.forEachRef(ctx, names...)
	usage := Usage{Requests: 1}
	if err != nil {
		return nil, usage, err
	}
	got := make(map[string]RefValue, len(names))
	for _, n := range names {
		got[n] = Absent()
	}
	for _, r := range refs {
		if _, asked := got[r.Name]; asked {
			got[r.Name] = At(r.ID)
		}
	}
	return got, usage, nil
}

// ListRefs implements Driver.
func (l *Local) ListRefs(ctx context.Context, prefix string) ([]Ref, error) {
	return l.forEachRef(ctx, prefix)
}

// ReadRefCommit implements Driver: one request finds the ref, one reads
// its commit.
func (l *Local) ReadRefCommit(ctx context.Context, name string) (Commit, bool, error) {
	refs, err := l.forEachRef(ctx, name)
	if err != nil {
		return Commit{}, false, err
	}
	i := -1
	for j, r := range refs {
		if r.Name == name {
			i = j
		}
	}
	if i < 0 {
		return Commit{}, false, nil
	}
	raw, err := l.read(ctx, nil, "cat-file", "commit", refs[i].ID)
	if err != nil {
		return Commit{}, false, err
	}
	c, err := parseCommit(refs[i].ID, raw)
	if err != nil {
		return Commit{}, false, err
	}
	return c, true, nil
}

// parseCommit reads a raw commit object: headers, a blank line, then the
// message verbatim.
func parseCommit(id string, raw []byte) (Commit, error) {
	headers, message, ok := bytes.Cut(raw, []byte("\n\n"))
	if !ok {
		headers, message = bytes.TrimSuffix(raw, []byte("\n")), nil
	}
	c := Commit{ID: id, Message: string(message)}
	var err error
	for line := range strings.Lines(string(headers)) {
		key, value, _ := strings.Cut(strings.TrimSuffix(line, "\n"), " ")
		switch key {
		case "tree":
			c.Tree = value
		case "parent":
			c.Parents = append(c.Parents, value)
		case "author":
			c.Author, err = parseSignature(value)
		case "committer":
			c.Committer, err = parseSignature(value)
		}
		if err != nil {
			return Commit{}, fmt.Errorf("githost: commit %s %s: %w", id, key, err)
		}
	}
	if c.Tree == "" {
		return Commit{}, fmt.Errorf("githost: commit %s has no tree", id)
	}
	return c, nil
}

// parseSignature reads "Name <email> seconds +hhmm".
func parseSignature(s string) (Signature, error) {
	open, closing := strings.IndexByte(s, '<'), strings.LastIndexByte(s, '>')
	if open < 0 || closing < open {
		return Signature{}, fmt.Errorf("signature %q has no <email>", s)
	}
	fields := strings.Fields(s[closing+1:])
	if len(fields) != 2 {
		return Signature{}, fmt.Errorf("signature %q has no date and offset", s)
	}
	secs, err := strconv.ParseInt(fields[0], 10, 64)
	if err != nil {
		return Signature{}, fmt.Errorf("signature %q date: %w", s, err)
	}
	zone, err := parseOffset(fields[1])
	if err != nil {
		return Signature{}, fmt.Errorf("signature %q: %w", s, err)
	}
	return Signature{
		Name:  strings.TrimSpace(s[:open]),
		Email: s[open+1 : closing],
		When:  time.Unix(secs, 0).In(zone),
	}, nil
}

func parseOffset(s string) (*time.Location, error) {
	if len(s) != 5 || (s[0] != '+' && s[0] != '-') {
		return nil, fmt.Errorf("offset %q is not +hhmm", s)
	}
	hh, err1 := strconv.Atoi(s[1:3])
	mm, err2 := strconv.Atoi(s[3:5])
	if err := errors.Join(err1, err2); err != nil {
		return nil, fmt.Errorf("offset %q: %w", s, err)
	}
	offset := hh*3600 + mm*60
	if s[0] == '-' {
		offset = -offset
	}
	return time.FixedZone("", offset), nil
}

// ReadBlob implements Driver. One request asks for the object's type and for
// the path, as git also resolves a path through a tree or a tag id.
func (l *Local) ReadBlob(ctx context.Context, commit, path string) ([]byte, bool, error) {
	out, err := l.read(ctx, strings.NewReader(commit+"\n"+commit+":"+path+"\n"), "cat-file", "--batch")
	if err != nil {
		return nil, false, err
	}
	object, rest, err := nextRecord(out)
	if err != nil || object.kind != "commit" {
		return nil, false, err
	}
	blob, _, err := nextRecord(rest)
	switch {
	case err != nil || blob.kind == "":
		return nil, false, err
	case blob.kind != "blob":
		return nil, false, fmt.Errorf("githost: %s at %s is a %s, not a blob", path, commit, blob.kind)
	}
	return blob.body, true, nil
}

// batchRecord is one answer of cat-file --batch. The zero batchRecord is a
// miss.
type batchRecord struct {
	kind string
	body []byte
}

// nextRecord splits the first record, "<id> <type> <size>\n<body>\n", from
// out and returns the rest.
func nextRecord(out []byte) (batchRecord, []byte, error) {
	header, rest, _ := bytes.Cut(out, []byte("\n"))
	// A miss echoes the request, so a path with spaces holds them; a found
	// header ends in the size.
	if bytes.HasSuffix(header, []byte(" missing")) {
		return batchRecord{}, rest, nil
	}
	fields := strings.Fields(string(header))
	if len(fields) != 3 {
		return batchRecord{}, nil, fmt.Errorf("githost: cat-file printed %q", header)
	}
	size, err := strconv.Atoi(fields[2])
	if err != nil || size < 0 || size >= len(rest) {
		return batchRecord{}, nil, fmt.Errorf("githost: cat-file printed %q for %d bytes", header, len(rest))
	}
	return batchRecord{kind: fields[1], body: rest[:size]}, rest[size+1:], nil
}

// RepoInfo implements Driver. A repository on this machine is private.
func (l *Local) RepoInfo(ctx context.Context) (RepoInfo, error) {
	out, err := l.read(ctx, nil, "symbolic-ref", "HEAD")
	if err != nil {
		return RepoInfo{}, err
	}
	head := strings.TrimSpace(string(out))
	branch, ok := strings.CutPrefix(head, "refs/heads/")
	if !ok {
		return RepoInfo{}, fmt.Errorf("githost: HEAD names %q, not a branch", head)
	}
	return RepoInfo{DefaultBranch: branch, Visibility: VisibilityPrivate}, nil
}

// Clock implements Driver.
func (l *Local) Clock(context.Context) (time.Time, error) { return l.now(), nil }

// CreateCommit implements Driver. A zero date is the local clock's; the
// empty tree is written first, as a repository need not hold it.
func (l *Local) CreateCommit(ctx context.Context, spec CommitSpec) (string, Usage, error) {
	var usage Usage
	tree := spec.Tree
	if tree == "" {
		usage.Requests++
		out, err := l.read(ctx, strings.NewReader(""), "mktree")
		usage.Writes += writes(err)
		if err != nil {
			return "", usage, err
		}
		tree = strings.TrimSpace(string(out))
	}
	now := l.now()
	author := spec.Author
	if author.When.IsZero() {
		author.When = now
	}
	committer := Signature{Name: author.Name, Email: author.Email}
	if spec.Committer != nil {
		committer = *spec.Committer
	}
	if committer.When.IsZero() {
		committer.When = now
	}
	args := []string{"commit-tree", tree}
	for _, p := range spec.Parents {
		args = append(args, "-p", p)
	}
	usage.Requests++
	out, err := l.run(ctx, l.dir, strings.NewReader(spec.Message), &author, &committer, args...)
	usage.Writes += writes(err)
	if err != nil {
		return "", usage, err
	}
	return strings.TrimSpace(string(out)), usage, nil
}

// Transact implements Driver: a fetch from tx.Send.From when tx sends a
// commit, then one update-ref transaction.
func (l *Local) Transact(ctx context.Context, tx Transaction) (string, Usage, error) {
	var usage Usage
	var written string
	if tx.Send != nil {
		usage.Requests++
		_, err := l.read(ctx, nil, "fetch", "--quiet", "--no-tags", "--no-write-fetch-head", tx.Send.From, tx.Send.Commit)
		usage.Writes += writes(err)
		if err != nil {
			return "", usage, err
		}
		written = tx.Send.Commit
	}
	var script strings.Builder
	script.WriteString("start\n")
	for _, u := range tx.Updates {
		switch {
		case u.Old.IsAbsent():
			fmt.Fprintf(&script, "create %s %s\n", u.Name, u.New.ID())
		case u.New.IsAbsent():
			fmt.Fprintf(&script, "delete %s %s\n", u.Name, u.Old.ID())
		default:
			fmt.Fprintf(&script, "update %s %s %s\n", u.Name, u.New.ID(), u.Old.ID())
		}
	}
	script.WriteString("prepare\ncommit\n")
	usage.Requests++
	_, err := l.read(ctx, strings.NewReader(script.String()), "update-ref", "--stdin")
	usage.Writes += writes(err)
	if err != nil {
		return "", usage, err
	}
	return written, usage, nil
}

// PushFirstContent implements Driver. It is not bounded by RequestTimeout,
// as it may send a whole history.
func (l *Local) PushFirstContent(ctx context.Context, push FirstPush) (Usage, error) {
	_, err := l.runUnbounded(ctx, push.From, nil, nil, nil,
		"push", "--quiet", "--force-with-lease="+push.Ref+":"+push.Expected.ID(),
		gitcli.FileURL(l.dir), push.Commit+":"+push.Ref)
	return Usage{Requests: 1, Writes: writes(err)}, err
}

// writes is the host writes a write request made: none when it was
// refused, else one, whether or not it applied.
func writes(err error) int {
	if _, refused := errors.AsType[*RefusedError](err); refused {
		return 0
	}
	return 1
}

// ProbeWrite implements Driver.
func (l *Local) ProbeWrite(ctx context.Context) (Usage, error) {
	_, err := l.read(ctx, strings.NewReader(probeContent()), "hash-object", "-w", "--stdin")
	return Usage{Requests: 1, Writes: writes(err)}, err
}

// Remote implements Driver.
func (l *Local) Remote() (Remote, error) { return Remote{URL: gitcli.FileURL(l.dir)}, nil }
