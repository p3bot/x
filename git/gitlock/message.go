package gitlock

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/p3bot/x/clikit/duration"
	"github.com/p3bot/x/git/githost"
)

const messageVersion = 1

// message is the lock commit's message. Nonce keeps two acquisitions by one
// holder in one second from being the same commit, and so the same token.
// Started is read, never written: the lock's start is its commit's
// committer date, which the host sets.
type message struct {
	V       int    `json:"v"`
	Kind    Kind   `json:"kind"`
	Holder  string `json:"holder"`
	Host    string `json:"host"`
	PID     int    `json:"pid"`
	Started string `json:"started,omitempty"`
	Limit   string `json:"limit,omitempty"`
	Nonce   string `json:"nonce,omitempty"`
}

func encode(m message) (string, error) {
	b, err := json.Marshal(m)
	if err != nil {
		return "", fmt.Errorf("gitlock: encode lock message: %w", err)
	}
	return string(b), nil
}

// Info is a lock as the host holds it.
type Info struct {
	ID     string
	Kind   Kind
	Holder string
	Host   string
	PID    int
	// Start is the lock's start by the host's clock.
	Start time.Time
	// Age is the host's clock less Start, never negative.
	Age time.Duration
	// Limit is a command lock's limit; zero means the lock never expires.
	Limit time.Duration
	// Token is the lock commit's id, the fencing token.
	Token string
	// Problem says why the message could not be read. The lock is then held,
	// never expires, and has no Kind or holder; only a force-release ends it.
	Problem string
}

// Expired reports whether the lock is a command lock whose limit has passed.
func (i Info) Expired() bool { return i.Limit > 0 && i.Age >= i.Limit }

// lasting reports whether the lock is held until somebody ends it. A message
// that cannot be read counts as one.
func (i Info) lasting() bool { return i.Kind != KindCommand || i.Limit == 0 }

// decode reads a lock commit. It never fails: a message it cannot read
// yields an Info with Problem set, which is held and never taken over.
func decode(id string, c githost.Commit, hostNow time.Time) (info Info) {
	info = Info{ID: id, Token: c.ID, Start: c.Committer.When}
	defer func() { info.Age = max(hostNow.Sub(info.Start), 0) }()
	var m message
	switch err := json.Unmarshal([]byte(c.Message), &m); {
	case err != nil:
		info.Problem = "the lock message is not valid JSON"
		return info
	case m.V != messageVersion:
		info.Problem = fmt.Sprintf("the lock message is version %d, not %d", m.V, messageVersion)
		return info
	case !m.Kind.valid():
		info.Problem = fmt.Sprintf("the lock message has kind %q", m.Kind)
		return info
	}
	if m.Started != "" {
		started, err := time.Parse(time.RFC3339, m.Started)
		if err != nil {
			info.Problem = fmt.Sprintf("the lock message has started %q, not an RFC 3339 time", m.Started)
			return info
		}
		info.Start = started
	}
	if m.Kind == KindCommand && m.Limit != "" {
		limit, err := duration.Parse(m.Limit)
		if err != nil {
			info.Problem = fmt.Sprintf("the lock message has limit %q: %v", m.Limit, err)
			return info
		}
		info.Limit = limit
	}
	info.Kind, info.Holder, info.Host, info.PID = m.Kind, m.Holder, m.Host, m.PID
	return info
}
