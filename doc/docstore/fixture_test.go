package docstore

import (
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/doc/docaddress"
	"github.com/p3bot/x/doc/docformat"
	"github.com/p3bot/x/git/gitcli"
	"github.com/p3bot/x/internal/gittest"
)

const (
	idA = "aaaaaaaaa2"
	idB = "bbbbbbbbb2"
	idC = "ccccccccc2"
)

// testDir is the store's directory in a repository whose files a test gives. A
// store that a test creates by its name alone has a directory of that name.
const testDir = ".docstore"

const configPath = testDir + "/" + docformat.ConfigFile

var testIdentity = gitcli.Identity{Name: "Ann Author", Email: "ann@example.com"}

// testKind is the kind of the tool that a test runs as.
var testKind = Kind{
	StoreKind: docformat.StoreKind{Name: "document", Extension: ".md", Syntax: docformat.SyntaxMarkdown},
	NewDocument: func(a docaddress.Address) []byte {
		title := strings.ReplaceAll(path.Base(a.Path()), "-", " ")
		return []byte("# " + strings.ToUpper(title[:1]) + title[1:] + "\n")
	},
}

// declared is what every config.cue of a store of testKind starts with.
const declared = "format: \"docstore\"\nkind: {name: \"document\", extension: \".md\", syntax: \"markdown\"}\n"

func declare(kind docformat.StoreKind) string {
	return "format: \"docstore\"\nkind: " + kind.String() + "\n"
}

func testLayout(t *testing.T) Layout {
	root := t.TempDir()
	return Layout{
		Config:    filepath.Join(root, "config"),
		Data:      filepath.Join(root, "data"),
		State:     filepath.Join(root, "state"),
		Cache:     filepath.Join(root, "cache"),
		AgentRoot: filepath.Join(root, "agents"),
	}
}

func openStores(t *testing.T, l Layout, set Settings) *Stores {
	t.Helper()
	s, err := New(Options{Kind: testKind, Layout: l, Settings: set, Git: gitcli.ProcessEnv(), Host: "laptop", PID: 42})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// newStores returns the Stores of a new Layout, with an identity to commit as.
func newStores(t *testing.T) *Stores {
	t.Helper()
	gittest.Hermetic(t)
	return openStores(t, testLayout(t), Settings{Identity: testIdentity})
}

func initStore(t *testing.T, s *Stores, name, alias string) Store {
	t.Helper()
	created, err := s.InitLocal(t.Context(), NewLocalStore{Name: name, Alias: alias})
	if err != nil {
		t.Fatalf("InitLocal(%s, %s): %v", name, alias, err)
	}
	return created.Store
}

// gone as a file's content removes it.
const gone = "\x00gone"

// commitTo commits files, by path from the top of the repository, on top of
// the head of the repository in dir.
func commitTo(t *testing.T, dir string, files map[string]string) string {
	t.Helper()
	var b strings.Builder
	data := func(s string) { fmt.Fprintf(&b, "data %d\n%s\n", len(s), s) }
	fmt.Fprintf(&b, "commit refs/heads/main\ncommitter Web Editor <web@example.com> 1800000000 +1000\n")
	data("outside")
	b.WriteString("from refs/heads/main^0\n")
	for _, p := range slices.Sorted(maps.Keys(files)) {
		if files[p] == gone {
			fmt.Fprintf(&b, "D %s\n", p)
			continue
		}
		fmt.Fprintf(&b, "M 100644 inline %s\n", p)
		data(files[p])
	}
	gittest.RunInput(t, dir, b.String(), "fast-import", "--quiet")
	return gittest.Run(t, dir, "rev-parse", "main")
}

// commitDocs is commitTo with paths relative to the store's directory, on the host
// of the store. A hosted store's clone then has the commit as its head, and none of its
// new blobs.
func commitDocs(t *testing.T, s *Stores, st Store, files map[string]string) string {
	t.Helper()
	full := map[string]string{}
	for p, content := range files {
		full[st.at("").path(p)] = content
	}
	head := commitTo(t, hostDir(t, s, st), full)
	followAsSync(t, s, st, head)
	return head
}

func rowPath(t *testing.T, id string) string {
	t.Helper()
	p, err := docformat.RowPath(id)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// wantCode asserts the code and exit of err as a CLI would report them, and
// returns its payload.
func wantCode(t *testing.T, err error, code string, exit int) fault.ErrorPayload {
	t.Helper()
	if err == nil {
		t.Fatalf("no error, want %s", code)
	}
	p := fault.Payload(err)
	if p.Code != code || p.Exit() != exit {
		t.Fatalf("error %v has code %s and exit %d, want %s and %d", err, p.Code, p.Exit(), code, exit)
	}
	if p.Fix == "" {
		t.Errorf("%s error %v has no fix", code, err)
	}
	return *p
}

func detail(p fault.ErrorPayload, key string) string {
	for _, pair := range p.Details {
		if pair[0] == key {
			return pair[1]
		}
	}
	return ""
}

// snapshot reads every file under the Layout, and lists its directories.
func snapshot(t *testing.T, l Layout) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(filepath.Dir(l.Config), func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			files[p] = "directory"
			return nil
		}
		b, err := os.ReadFile(p)
		files[p] = string(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func writeFile(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func exists(t *testing.T, p string) bool {
	t.Helper()
	_, err := os.Stat(p)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	return err == nil
}

// corruptIndex overwrites the closed index file. From offset zero it cannot be
// opened; from past the first page the damage shows only when it is read.
func corruptIndex(t *testing.T, s *Stores, offset int64) {
	t.Helper()
	f, err := os.OpenFile(s.layout.indexFile(), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	info, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() <= offset {
		t.Fatalf("index holds %d bytes, want more than %d", info.Size(), offset)
	}
	if _, err := f.WriteAt([]byte(strings.Repeat("garbage!", int(info.Size()-offset)/8)), offset); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// sqlExec runs statement on the index file, which no Stores may have open.
func sqlExec(t *testing.T, s *Stores, statement string) {
	t.Helper()
	db, err := sql.Open("sqlite", s.layout.indexFile())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), statement); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

// attachmentLines describes attachments as "name size type", with "?" for a
// size that is not known.
func attachmentLines(atts []AttachmentInfo) []string {
	out := make([]string, len(atts))
	for i, a := range atts {
		size := "?"
		if a.Size != nil {
			size = strconv.FormatInt(*a.Size, 10)
		}
		out[i] = a.Name + " " + size + " " + a.MediaType
	}
	return out
}

func body(t *testing.T, s *Stores, input string) string {
	t.Helper()
	got, err := s.Get(t.Context(), Input{Text: input})
	if err != nil {
		t.Fatalf("Get(%s): %v", input, err)
	}
	return string(got.Body)
}

// saveSettings changes the settings of a store on this machine.
func saveSettings(t *testing.T, s *Stores, store string, change func(*StoreSettings)) {
	t.Helper()
	if _, err := s.ChangeSettings(t.Context(), store, change); err != nil {
		t.Fatalf("ChangeSettings(%s): %v", store, err)
	}
}

func setReadOnly(t *testing.T, s *Stores, store string, on bool) {
	t.Helper()
	saveSettings(t, s, store, func(set *StoreSettings) { set.ReadOnly = &on })
}
