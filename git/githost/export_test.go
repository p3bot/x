package githost

import (
	"io"
	"time"
)

// SetRequestTimeout shortens the per-request bound, so a test sees it fire.
func (m *Memory) SetRequestTimeout(d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.requestTimeout = d
}

// SetRequestTimeout shortens the per-request bound, so a test sees it fire.
func (l *Local) SetRequestTimeout(d time.Duration) { l.requestTimeout = d }

// SetRequestTimeout shortens the per-request bound, so a test sees it fire.
func (g *GitHub) SetRequestTimeout(d time.Duration) { g.requestTimeout = d }

// RunHelper is runHelper.
var RunHelper = runHelper

// ClassifyPush is classifyGit for a push.
func ClassifyPush(err error) error { return classifyGit(err, gitPush) }

// ClassifyFetch is classifyGit for a fetch.
func ClassifyFetch(err error) error { return classifyGit(err, gitFetch) }

// ClassifyLocal is classifyLocal.
var ClassifyLocal = classifyLocal

// NoteDate is noteDate.
func (g *GitHub) NoteDate(date, received time.Time) { g.noteDate(date, received) }

// NewBase64Reader is the streamed blob encoder over src.
func NewBase64Reader(src []byte) io.Reader { return &base64Reader{src: src} }
