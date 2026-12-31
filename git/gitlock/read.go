package gitlock

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// Read reads lock id from the host, never from a clone. It reports false
// when the lock is absent.
func (l *Locks) Read(ctx context.Context, id string) (Info, bool, error) {
	ref, err := l.refName(id)
	if err != nil {
		return Info{}, false, err
	}
	info, _, held, err := l.readRef(ctx, id, ref)
	return info, held, err
}

// readRef reads the lock at ref, with the host time its age was taken at.
func (l *Locks) readRef(ctx context.Context, id, ref string) (info Info, hostNow time.Time, held bool, err error) {
	c, ok, err := l.host.ReadRefCommit(ctx, ref)
	if err != nil || !ok {
		return Info{}, time.Time{}, false, err
	}
	hostNow, err = l.host.Clock(ctx)
	if err != nil {
		return Info{}, time.Time{}, false, err
	}
	return decode(id, c, hostNow), hostNow, true, nil
}

// List reads every lock of the namespace from the host, sorted by id. A
// lock released while the list is read is left out. Every age is taken at one
// reading of the host's clock.
func (l *Locks) List(ctx context.Context) ([]Info, error) {
	refs, err := l.host.ListRefs(ctx, l.prefix)
	if err != nil {
		return nil, err
	}
	if len(refs) == 0 {
		return nil, nil
	}
	hostNow, err := l.host.Clock(ctx)
	if err != nil {
		return nil, err
	}
	var infos []Info
	for _, r := range refs {
		id := strings.TrimPrefix(r.Name, l.prefix)
		if strings.Contains(id, "/") {
			continue
		}
		c, ok, err := l.host.ReadRefCommit(ctx, r.Name)
		if err != nil {
			return nil, fmt.Errorf("gitlock: read lock %s: %w", id, err)
		}
		if ok {
			infos = append(infos, decode(id, c, hostNow))
		}
	}
	return infos, nil
}

// Count returns how many locks each namespace of the repository holds, by its
// name, for a change that no lock of any may be held through. A namespace with
// none is left out. It reads the refs alone, so a lock counts whatever its
// message says.
func (l *Locks) Count(ctx context.Context) (map[string]int, error) {
	refs, err := l.host.ListRefs(ctx, lockPrefix)
	if err != nil {
		return nil, err
	}
	counts := map[string]int{}
	for _, r := range refs {
		namespace, id, ok := strings.Cut(strings.TrimPrefix(r.Name, lockPrefix), "/")
		if ok && !strings.Contains(id, "/") {
			counts[namespace]++
		}
	}
	return counts, nil
}

// CheckFree fails with LOCKED when lock id is held by another checkout, or by
// anything else that never expires. A command lock with a limit passes, since
// it ends with its command. label is as in Request.
func (l *Locks) CheckFree(ctx context.Context, id, label string) error {
	cur, held, err := l.Read(ctx, id)
	if err != nil {
		return err
	}
	if held && cur.lasting() {
		return l.locked(cur, labelOr(label, id))
	}
	return nil
}
