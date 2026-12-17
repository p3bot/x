package githost

import (
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/p3bot/x/clikit/fault"
)

// Memory is a host held in memory, with real compare-and-swap semantics.
// Its object ids are deterministic but are not git's, and it holds only
// objects written to it, so a Send or a first push must name a commit
// already there.
//
// Tests shape it through its own methods: the host clock, a per-request
// latency, trees to read blobs from, and faults for coming transactions.
// It is safe for concurrent use.
type Memory struct {
	trace          Trace
	requestTimeout time.Duration

	mu        sync.Mutex
	refs      map[string]string
	objects   map[string]memoryObject
	emptyTree string
	now       func() time.Time
	latency   time.Duration
	faults    []Fault
	pushRules map[string]PushRule
}

type memoryObject struct {
	commit *Commit
	tree   map[string][]byte
	blob   []byte
}

// NewMemory returns an empty in-memory host, on the default branch "main",
// private, with the local clock and no latency.
func NewMemory(trace Trace) *Memory {
	m := &Memory{
		trace:          trace,
		requestTimeout: RequestTimeout,
		refs:           map[string]string{},
		objects:        map[string]memoryObject{},
		now:            time.Now,
		pushRules:      map[string]PushRule{},
	}
	m.emptyTree = m.PutTree(nil)
	return m
}

// SetClock sets the host clock that Clock returns and that dates commits.
func (m *Memory) SetClock(now func() time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.now = now
}

// SetLatency sets the wait before each request is performed.
func (m *Memory) SetLatency(d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.latency = d
}

// SetPushRule sets the answer PushRule gives for the branch ref, whether or
// not it exists. It stops no write: a Refuse fault does that.
func (m *Memory) SetPushRule(ref string, rule PushRule) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pushRules[ref] = rule
}

// PutTree stores a tree of files, keyed by slash-separated path, and returns
// its id. It is setup, not a host request.
func (m *Memory) PutTree(files map[string][]byte) string {
	var b strings.Builder
	tree := make(map[string][]byte, len(files))
	for _, p := range slices.Sorted(maps.Keys(files)) {
		tree[p] = slices.Clone(files[p])
		fmt.Fprintf(&b, "%s\x00%x\n", p, sha1.Sum(files[p]))
	}
	id := objectID("tree", b.String())
	m.mu.Lock()
	defer m.mu.Unlock()
	m.objects[id] = memoryObject{tree: tree}
	return id
}

// Fault is a raw failure a test host gives one transaction. The in-memory
// host acts on it, and so does a fake host outside this package, through the
// read-only accessors.
type Fault struct {
	kind       FaultKind
	refs       []string
	retryAfter time.Duration
	err        error
}

// FaultKind is what a Fault does to a transaction. The zero FaultKind is no
// fault.
type FaultKind int

// Fault kinds.
const (
	FaultDropBeforeApply FaultKind = iota + 1
	FaultDropAfterApply
	FaultApplyOnly
	FaultRefuse
	FaultRateLimit
)

// Kind returns what f does.
func (f Fault) Kind() FaultKind { return f.kind }

// Refs returns the refs an ApplyOnly fault applies, or nil for any other.
func (f Fault) Refs() []string { return slices.Clone(f.refs) }

// RetryAfter returns the wait a RateLimit fault asks for.
func (f Fault) RetryAfter() time.Duration { return f.retryAfter }

// Err returns the error a Refuse fault refuses with.
func (f Fault) Err() error { return f.err }

// DropBeforeApply fails the transaction ambiguously, leaving every ref at
// its old value.
func DropBeforeApply() Fault { return Fault{kind: FaultDropBeforeApply} }

// DropAfterApply applies the transaction, then fails it ambiguously.
func DropAfterApply() Fault { return Fault{kind: FaultDropAfterApply} }

// ApplyOnly applies the updates of the named refs alone, then fails the
// transaction ambiguously. Nothing applies when any expected old value is
// wrong.
func ApplyOnly(refs ...string) Fault { return Fault{kind: FaultApplyOnly, refs: slices.Clone(refs)} }

// Refuse refuses the transaction with err, which carries a canonical code.
func Refuse(err error) Fault { return Fault{kind: FaultRefuse, err: err} }

// RateLimit turns the transaction away, asking for a wait of retryAfter.
func RateLimit(retryAfter time.Duration) Fault {
	return Fault{kind: FaultRateLimit, retryAfter: retryAfter}
}

// InjectFault queues f for the next transaction that has none; each
// transaction takes one fault, in the order injected.
func (m *Memory) InjectFault(f Fault) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.faults = append(m.faults, f)
}

// errDropped is the ambiguous failure of a dropped transaction.
var errDropped = errors.New("memory: the connection dropped")

// request waits out the latency, bounded by RequestTimeout, then performs
// do under the lock and traces it. A request whose context ends during the
// wait is not performed or traced.
func (m *Memory) request(ctx context.Context, name string, do func()) error {
	start := time.Now()
	m.mu.Lock()
	latency, timeout := m.latency, m.requestTimeout
	m.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("memory %s: %w", name, context.Cause(ctx))
	}
	if latency > 0 {
		timer := time.NewTimer(latency)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			return fmt.Errorf("memory %s: %w", name, context.Cause(ctx))
		}
	}
	m.mu.Lock()
	do()
	m.mu.Unlock()
	m.trace.emit(Event{Name: "memory " + name, Start: start, Duration: time.Since(start)})
	return nil
}

func (m *Memory) value(name string) RefValue {
	if id, ok := m.refs[name]; ok {
		return At(id)
	}
	return Absent()
}

func (m *Memory) set(name string, v RefValue) {
	if v.IsAbsent() {
		delete(m.refs, name)
	} else {
		m.refs[name] = v.ID()
	}
}

// ReadRefs implements Driver.
func (m *Memory) ReadRefs(ctx context.Context, names []string) (map[string]RefValue, Usage, error) {
	got := make(map[string]RefValue, len(names))
	err := m.request(ctx, "read refs", func() {
		for _, n := range names {
			got[n] = m.value(n)
		}
	})
	if err != nil {
		return nil, Usage{}, err
	}
	return got, Usage{Requests: 1}, nil
}

// ListRefs implements Driver.
func (m *Memory) ListRefs(ctx context.Context, prefix string) ([]Ref, error) {
	var refs []Ref
	err := m.request(ctx, "list refs", func() {
		for name, id := range m.refs {
			if strings.HasPrefix(name, prefix) {
				refs = append(refs, Ref{Name: name, ID: id})
			}
		}
	})
	slices.SortFunc(refs, func(a, b Ref) int { return strings.Compare(a.Name, b.Name) })
	return refs, err
}

// ReadRefCommit implements Driver.
func (m *Memory) ReadRefCommit(ctx context.Context, name string) (Commit, bool, error) {
	var c *Commit
	var id string
	err := m.request(ctx, "read ref commit", func() {
		id = m.refs[name]
		c = m.objects[id].commit
	})
	switch {
	case err != nil:
		return Commit{}, false, err
	case id == "":
		return Commit{}, false, nil
	case c == nil:
		return Commit{}, false, fmt.Errorf("memory: ref %s is at %s, which is not a commit", name, id)
	}
	out := *c
	out.Parents = slices.Clone(c.Parents)
	return out, true, nil
}

// ReadBlob implements Driver.
func (m *Memory) ReadBlob(ctx context.Context, commit, path string) ([]byte, bool, error) {
	var blob []byte
	var found bool
	err := m.request(ctx, "read blob", func() {
		c := m.objects[commit].commit
		if c == nil {
			return
		}
		blob, found = m.objects[c.Tree].tree[path]
	})
	return slices.Clone(blob), found, err
}

// RepoInfo implements Driver.
func (m *Memory) RepoInfo(ctx context.Context) (RepoInfo, error) {
	err := m.request(ctx, "read repository", func() {})
	return RepoInfo{DefaultBranch: "main", Visibility: VisibilityPrivate}, err
}

// PushRule implements Driver: allowed, until SetPushRule says otherwise.
func (m *Memory) PushRule(ctx context.Context, ref string) (PushRule, error) {
	var rule PushRule
	err := m.request(ctx, "read push rule", func() {
		var set bool
		if rule, set = m.pushRules[ref]; !set {
			rule = PushAllowed()
		}
	})
	return rule, err
}

// Clock implements Driver.
func (m *Memory) Clock(ctx context.Context) (time.Time, error) {
	var now time.Time
	err := m.request(ctx, "read clock", func() { now = m.now() })
	return now, err
}

// CreateCommit implements Driver. A zero date is the host clock's.
func (m *Memory) CreateCommit(ctx context.Context, spec CommitSpec) (string, Usage, error) {
	var id string
	var refused error
	err := m.request(ctx, "create commit", func() {
		tree := spec.Tree
		if tree == "" {
			tree = m.emptyTree
		}
		if m.objects[tree].tree == nil {
			refused = badRequest(fmt.Sprintf("tree %s is not on the host", tree))
			return
		}
		for _, p := range spec.Parents {
			if m.objects[p].commit == nil {
				refused = badRequest(fmt.Sprintf("parent %s is not a commit on the host", p))
				return
			}
		}
		now := m.now()
		c := Commit{Tree: tree, Parents: slices.Clone(spec.Parents), Author: spec.Author, Message: spec.Message}
		if c.Author.When.IsZero() {
			c.Author.When = now
		}
		if spec.Committer != nil {
			c.Committer = *spec.Committer
		} else {
			c.Committer = Signature{Name: c.Author.Name, Email: c.Author.Email}
		}
		if c.Committer.When.IsZero() {
			c.Committer.When = now
		}
		c.ID = commitID(c)
		m.objects[c.ID] = memoryObject{commit: &c}
		id = c.ID
	})
	switch {
	case err != nil:
		return "", Usage{}, err
	case refused != nil:
		return "", Usage{Requests: 1}, refused
	}
	return id, Usage{Requests: 1, Writes: 1}, nil
}

func commitID(c Commit) string {
	sig := func(s Signature) string {
		return fmt.Sprintf("%s <%s> %d %s", s.Name, s.Email, s.When.Unix(), s.When.Format("-0700"))
	}
	var b strings.Builder
	fmt.Fprintf(&b, "tree %s\n", c.Tree)
	for _, p := range c.Parents {
		fmt.Fprintf(&b, "parent %s\n", p)
	}
	fmt.Fprintf(&b, "author %s\ncommitter %s\n\n%s", sig(c.Author), sig(c.Committer), c.Message)
	return objectID("commit", b.String())
}

// objectID is the in-memory id of an object of kind with body.
func objectID(kind, body string) string {
	sum := sha1.Sum([]byte(kind + "\x00" + body))
	return hex.EncodeToString(sum[:])
}

// Transact implements Driver, taking the next injected fault.
func (m *Memory) Transact(ctx context.Context, tx Transaction) (string, Usage, error) {
	var failure error
	usage := Usage{Requests: 1}
	err := m.request(ctx, "transact", func() {
		var f Fault
		if len(m.faults) > 0 {
			f, m.faults = m.faults[0], m.faults[1:]
		}
		switch f.kind {
		case FaultRateLimit:
			failure = &RateLimitedError{RetryAfter: f.retryAfter, Err: errors.New("memory: rate limited")}
			return
		case FaultRefuse:
			failure = &RefusedError{Err: f.err}
			return
		case 0, FaultDropBeforeApply, FaultDropAfterApply, FaultApplyOnly:
		}
		if failure = m.checkObjects(tx); failure != nil {
			return
		}
		usage.Writes = 1
		matches := m.matches(tx.Updates)
		switch f.kind {
		case 0:
			if !matches {
				failure = errors.New("memory: a ref is not at its expected old value")
				return
			}
			m.apply(tx.Updates, nil)
		case FaultDropBeforeApply:
			failure = errDropped
		case FaultDropAfterApply:
			if matches {
				m.apply(tx.Updates, nil)
			}
			failure = errDropped
		case FaultApplyOnly:
			if matches {
				m.apply(tx.Updates, f.refs)
			}
			failure = errDropped
		case FaultRateLimit, FaultRefuse:
		}
	})
	switch {
	case err != nil:
		return "", Usage{}, err
	case failure != nil:
		return "", usage, failure
	}
	if tx.Send != nil {
		return tx.Send.Commit, usage, nil
	}
	return "", usage, nil
}

// checkObjects refuses a transaction that names a commit the host lacks.
func (m *Memory) checkObjects(tx Transaction) error {
	if tx.Send != nil && m.objects[tx.Send.Commit].commit == nil {
		return badRequest(fmt.Sprintf("sent commit %s is not on the in-memory host, which receives no objects", tx.Send.Commit))
	}
	for _, u := range tx.Updates {
		if id := u.New.ID(); id != "" {
			if _, ok := m.objects[id]; !ok {
				return badRequest(fmt.Sprintf("ref %s new value %s is not on the host", u.Name, id))
			}
		}
	}
	return nil
}

func (m *Memory) matches(updates []RefUpdate) bool {
	for _, u := range updates {
		if m.value(u.Name) != u.Old {
			return false
		}
	}
	return true
}

// apply sets every update, or with only set, the updates of those refs.
func (m *Memory) apply(updates []RefUpdate, only []string) {
	for _, u := range updates {
		if only == nil || slices.Contains(only, u.Name) {
			m.set(u.Name, u.New)
		}
	}
}

// PushFirstContent implements Driver.
func (m *Memory) PushFirstContent(ctx context.Context, push FirstPush) (Usage, error) {
	var failure error
	usage := Usage{Requests: 1}
	err := m.request(ctx, "push", func() {
		if m.objects[push.Commit].commit == nil {
			failure = badRequest(fmt.Sprintf("pushed commit %s is not on the in-memory host, which receives no objects", push.Commit))
			return
		}
		usage.Writes = 1
		if m.value(push.Ref) != push.Expected {
			failure = fmt.Errorf("memory: stale lease: %s is not at %s", push.Ref, push.Expected)
			return
		}
		m.set(push.Ref, At(push.Commit))
	})
	if err != nil {
		return Usage{}, err
	}
	return usage, failure
}

// ProbeWrite implements Driver.
func (m *Memory) ProbeWrite(ctx context.Context) (Usage, error) {
	err := m.request(ctx, "probe write", func() {
		content := probeContent()
		m.objects[objectID("blob", content)] = memoryObject{blob: []byte(content)}
	})
	if err != nil {
		return Usage{}, err
	}
	return Usage{Requests: 1, Writes: 1}, nil
}

// Clone implements Driver: the in-memory host has no git repository.
func (m *Memory) Clone(context.Context, string) error { return errNoRepository() }

// FetchCommits implements Driver: the in-memory host has no git repository.
func (m *Memory) FetchCommits(context.Context, string, []string) error { return errNoRepository() }

// FetchObjects implements Driver: the in-memory host has no git repository.
func (m *Memory) FetchObjects(context.Context, string, []string) error { return errNoRepository() }

func errNoRepository() error {
	return badRequest("the in-memory host has no git repository to clone or fetch from")
}

// probeContent is the blob a write probe writes. It is unique, as git
// accepts a write of a blob it already holds without writing anything.
func probeContent() string { return "githost write probe " + rand.Text() + "\n" }

func badRequest(message string) error {
	return &RefusedError{Err: fault.CodeBadRequest.New("the host refused the request: "+message, "")}
}
