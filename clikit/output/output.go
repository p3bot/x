// Package output writes a CLI invocation's results, errors, warnings, notices,
// hints, and progress, honouring its runtime modes: text by default, the JSON
// envelope when JSON is on.
//
// Data writes a success and Err a failure, each as one reply. A failure that
// carries a result from fault.WithResult is one reply too: with JSON on, its
// envelope holds status error, the error, data, and warnings.
//
// An Output is built once per invocation and passed to commands; the package
// keeps no state of its own.
package output

import (
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/fatih/color"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/clikit/mode"
)

// Output writes one invocation's output to its stdout and stderr.
type Output struct {
	stdout    io.Writer
	stderr    io.Writer
	modes     mode.Modes
	errStyle  *color.Color
	warnStyle *color.Color
	dimStyle  *color.Color
}

// New returns an Output writing to stdout and stderr under m. Its styles are
// its own and stamped from m, so it never reads or sets fatih/color's
// package-wide switch.
func New(stdout, stderr io.Writer, m mode.Modes) *Output {
	o := &Output{
		stdout:    stdout,
		stderr:    stderr,
		modes:     m,
		errStyle:  color.New(color.FgRed),
		warnStyle: color.New(color.FgYellow),
		dimStyle:  color.New(color.Faint),
	}
	m.StampStyles(o.errStyle, o.warnStyle, o.dimStyle)
	return o
}

// Data writes a successful result. In text mode v is a Page or *Page, a
// Record or *Record, any other TextRenderer, a []string written one per line,
// or nil for no output, and each warning follows on stderr unless quiet. With
// JSON on, v and the warnings form one envelope on stdout. It returns
// rendering and write failures, so a lost result never exits 0.
func (o *Output) Data(v any, warnings ...fault.WarningPayload) error {
	v = deref(v)
	if o.modes.JSON() {
		return o.writeEnvelope(okEnvelope(v, warnings))
	}
	if err := o.renderText(v); err != nil {
		return fmt.Errorf("rendering result: %w", err)
	}
	for _, w := range warnings {
		o.Warning(w)
	}
	return nil
}

// deref turns a *Page or *Record into the value it points to, or nil, so the
// renderers see one form and a pointer never bypasses their special cases.
func deref(v any) any {
	switch p := v.(type) {
	case *Page:
		if p == nil {
			return nil
		}
		return *p
	case *Record:
		if p == nil {
			return nil
		}
		return *p
	}
	return v
}

func (o *Output) renderText(v any) error {
	switch t := v.(type) {
	case nil:
		return nil
	case Page:
		return o.renderPage(t)
	case Record:
		return o.renderRecord(t)
	case TextRenderer:
		return t.RenderText(o.stdout)
	case []string:
		for _, s := range t {
			if _, err := fmt.Fprintln(o.stdout, s); err != nil {
				return err
			}
		}
		return nil
	default:
		return fmt.Errorf("%T does not implement output.TextRenderer", v)
	}
}

// renderPage writes the indicator after the table, or to stderr when the
// fields were named so the TSV stays pure. Either way it is part of the
// result: it ignores quiet and its write error is returned, because a lost
// cursor cannot be recovered.
func (o *Output) renderPage(p Page) error {
	if err := p.validate(); err != nil {
		return err
	}
	if err := p.Table.RenderText(o.stdout); err != nil {
		return err
	}
	w := o.stdout
	if p.Table.Fields.Explicit() {
		w = o.stderr
	}
	_, err := fmt.Fprintln(w, p.indicator())
	return err
}

// renderRecord writes the record, and with named fields its response flags
// to stderr, so the TSV stays pure. Like a page's indicator they are part of
// the result: they ignore quiet and their write error is returned.
func (o *Output) renderRecord(r Record) error {
	if err := r.RenderText(o.stdout); err != nil {
		return err
	}
	if !r.Fields.Explicit() {
		return nil
	}
	return writeAligned(o.stderr, r.flagRows(), 1)
}

// Err writes err's payload and returns an error that wraps err, fixes the
// exit code at fault.ExitCode(err), and is marked printed. An exit code
// already fixed in err's chain, such as 128+signum, stands; otherwise the
// payload's applies. An error already printed is returned unchanged, and nil
// returns nil.
//
// In text mode the payload goes to stderr as "Error: <message>" with Code,
// Accepted, Retry after, one line per detail, and Fix last. With JSON on it is
// one envelope on stdout with status error, falling back to the text form on
// stderr when stdout fails.
//
// When err carries a result from fault.WithResult, the reply holds it too. In
// text mode the result goes to stdout as Data renders it, then each warning to
// stderr unless quiet, then the error. With JSON on the result and warnings
// join the error in the one envelope, which never carries next. A result that
// fails to render or encode adds a result detail to the printed error, and
// never changes the error returned; with JSON on, the envelope then goes
// without data. When that JSON reply falls back to stderr, the carried result
// is not written, and a result detail says why.
func (o *Output) Err(err error) error {
	if err == nil || fault.IsPrinted(err) {
		return err
	}
	p := fault.Payload(err)
	v, warnings, _ := fault.Result(err)
	v = deref(v)
	if o.modes.JSON() {
		written, encodedDetail, writeErr := o.writeErrorEnvelope(p, v, warnings)
		if !written {
			if writeErr != nil && v != nil && !encodedDetail {
				p.Details = withResultDetail(p.Details, "writing failed: "+writeErr.Error())
			}
			o.writeErrorText(p, warnings)
		}
	} else {
		if detail := guardResult("rendering", func() error { return o.renderText(v) }); detail != "" {
			p.Details = withResultDetail(p.Details, detail)
		}
		o.writeErrorText(p, warnings)
	}
	return fault.MarkPrinted(fault.WithFinalExit(fault.ExitCode(err), err))
}

// writeErrorEnvelope writes p, v, and the warnings as one envelope on stdout.
// written reports whether that write landed. encodedDetail reports whether
// this call already set the result detail from an encoding failure. writeErr
// is set only when a write was attempted and failed. When v cannot be encoded,
// the envelope goes without data and p gains that failure as its result detail.
func (o *Output) writeErrorEnvelope(p *fault.ErrorPayload, v any, warnings []fault.WarningPayload) (written bool, encodedDetail bool, writeErr error) {
	env := envelope{Status: statusError, Data: v, Error: p, Warnings: warnings}
	var data []byte
	detail := guardResult("encoding", func() (err error) {
		data, err = encodeEnvelope(env)
		return err
	})
	if detail != "" {
		if v == nil {
			return false, false, nil
		}
		p.Details = withResultDetail(p.Details, detail)
		env.Data = nil
		var err error
		if data, err = encodeEnvelope(env); err != nil {
			return false, true, nil
		}
		encodedDetail = true
	}
	if err := o.writeEncoded(data); err != nil {
		return false, encodedDetail, err
	}
	return true, encodedDetail, nil
}

// guardResult runs f, which renders or encodes a carried result, and returns
// its failure as the result detail, or "" when it succeeded. It recovers a
// panic, because the result's own code must never stop Err printing the error.
func guardResult(stage string, f func() error) (detail string) {
	defer func() {
		if r := recover(); r != nil {
			detail = fmt.Sprintf("%s panicked: %v", stage, r)
		}
	}()
	if err := f(); err != nil {
		return stage + " failed: " + err.Error()
	}
	return ""
}

// writeErrorText writes each warning, then p as the error block, to stderr.
func (o *Output) writeErrorText(p *fault.ErrorPayload, warnings []fault.WarningPayload) {
	for _, w := range warnings {
		o.Warning(w)
	}
	lines := [][2]string{{"Code", p.Code}}
	if len(p.ValidValues) > 0 {
		lines = append(lines, [2]string{"Accepted", strings.Join(p.ValidValues, ", ")})
	}
	writeDiagnostic(o.stderr, o.errStyle.Sprint("Error: "+cleanText(p.Message))+"\n")
	o.writeDetail(append(lines, tail(p.RetryAfter, p.Details, p.Fix)...))
}

// resultDetailKey names the detail that reports a carried result Err could
// not write.
const resultDetailKey = "result"

// withResultDetail returns d with msg as its result detail, replacing any the
// error already had, since Details keeps the first of a repeated key.
func withResultDetail(d fault.Details, msg string) fault.Details {
	d = slices.DeleteFunc(slices.Clone(d), func(pair [2]string) bool { return pair[0] == resultDetailKey })
	return append(d, [2]string{resultDetailKey, msg})
}

// Warning writes w to stderr unless quiet, with its Retry after, details, and
// Fix when set. A warning that belongs to a result rides with it instead, in
// Data or in a fault.WithResult error passed to Err, which puts it in the
// envelope when JSON is on.
func (o *Output) Warning(w fault.WarningPayload) {
	if o.modes.Quiet() {
		return
	}
	writeDiagnostic(o.stderr, o.warnStyle.Sprint("Warning: "+cleanText(w.Message))+"\n")
	o.writeDetail(tail(w.RetryAfter, w.Details, w.Fix))
}

// Notice writes msg to stderr as one line for a human, unless quiet or JSON is
// on. A notice of several lines is several calls.
func (o *Output) Notice(msg string) {
	if o.modes.Quiet() || o.modes.JSON() {
		return
	}
	writeDiagnostic(o.stderr, o.warnStyle.Sprint(cleanText(msg))+"\n")
}

// Hint writes "Hint: <msg>" to stderr as one line for a human, unless quiet or
// JSON is on.
func (o *Output) Hint(msg string) {
	if o.modes.Quiet() || o.modes.JSON() {
		return
	}
	writeDiagnostic(o.stderr, o.dimStyle.Sprint("Hint: "+cleanText(msg))+"\n")
}

// tail returns the lines errors and warnings share, in order: Retry after,
// the details, then Fix, which stays last as the action to take.
func tail(retryAfter string, details fault.Details, fix string) [][2]string {
	var lines [][2]string
	if retryAfter != "" {
		lines = append(lines, [2]string{"Retry after", retryAfter})
	}
	lines = append(lines, details.Lines()...)
	if fix != "" {
		lines = append(lines, [2]string{"Fix", fix})
	}
	return lines
}

// writeDetail writes indented, aligned "label: value" lines to stderr.
func (o *Output) writeDetail(lines [][2]string) {
	rows := make([][]string, len(lines))
	for i, l := range lines {
		rows[i] = []string{l[0] + ":", cleanText(l[1])}
	}
	var b strings.Builder
	_ = writeAligned(&b, rows, 1) // a strings.Builder never fails a write
	for line := range strings.Lines(b.String()) {
		writeDiagnostic(o.stderr, o.dimStyle.Sprint("  "+strings.TrimSuffix(line, "\n"))+"\n")
	}
}

// writeDiagnostic writes s to stderr and drops a write error, because a failed
// diagnostic has nowhere left to be reported. Results never go through it.
func writeDiagnostic(w io.Writer, s string) {
	_, _ = io.WriteString(w, s)
}

const (
	statusOK    = "ok"
	statusError = "error"
)

// envelope is the single stdout document when JSON is on.
type envelope struct {
	Status   string                 `json:"status"`
	Data     any                    `json:"data,omitempty"`
	Error    *fault.ErrorPayload    `json:"error,omitempty"`
	Warnings []fault.WarningPayload `json:"warnings,omitempty"`
	Next     string                 `json:"next,omitempty"`
}

func okEnvelope(v any, warnings []fault.WarningPayload) envelope {
	env := envelope{Status: statusOK, Data: v, Warnings: warnings}
	if v == nil {
		// omitempty would drop data, and a success always carries it.
		env.Data = json.RawMessage("null")
	}
	if p, ok := v.(interface{ NextCursor() string }); ok {
		env.Next = p.NextCursor()
	}
	return env
}

func (o *Output) writeEnvelope(env envelope) error {
	data, err := encodeEnvelope(env)
	if err != nil {
		return fmt.Errorf("encoding envelope: %w", err)
	}
	return o.writeEncoded(data)
}

func encodeEnvelope(env envelope) ([]byte, error) {
	return json.MarshalIndent(env, "", "  ")
}

func (o *Output) writeEncoded(data []byte) error {
	_, err := fmt.Fprintln(o.stdout, string(data))
	return err
}
