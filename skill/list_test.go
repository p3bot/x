package skill_test

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/skill"
)

func TestList(t *testing.T) {
	env := newEnv(t, "claude-code", "codex", "amp")
	s := newSkill(t)
	for _, rel := range []string{".agents/skills", ".claude/skills", ".config/amp/skills"} {
		writeFile(t, filepath.Join(home(env, rel), "tk", "SKILL.md"), testText, 0o644)
	}
	// hermes is not installed, so its copy has no claimant.
	writeFile(t, home(env, ".hermes/skills/tk/SKILL.md"), testText, 0o644)
	// A directory where SKILL.md should be is not a copy.
	if err := os.MkdirAll(home(env, ".codex/skills/tk/SKILL.md"), 0o755); err != nil {
		t.Fatal(err)
	}

	got, err := s.List(env, skill.Global)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	want := []skill.Copy{
		{Path: home(env, ".agents/skills/tk/SKILL.md"), Agents: []string{"amp", "codex"}},
		{Path: home(env, ".claude/skills/tk/SKILL.md"), Agents: []string{"claude-code"}},
		{Path: home(env, ".config/amp/skills/tk/SKILL.md"), Agents: []string{"amp"}},
		{Path: home(env, ".hermes/skills/tk/SKILL.md")},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("List = %+v, want %+v", got, want)
	}
}

// Agents that share a skills directory through a link share one copy.
func TestListLinkedRootsHoldOneCopy(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	tests := []struct {
		name         string
		target, link string
		installed    []string
		want         []skill.Copy
	}{
		{"link's agent not installed", ".claude/skills", ".kiro/skills", []string{"claude-code"},
			[]skill.Copy{{Path: ".claude/skills/tk/SKILL.md", Agents: []string{"claude-code"}}}},
		{"only the link's agent installed", ".claude/skills", ".kiro/skills", []string{"kiro"},
			[]skill.Copy{{Path: ".kiro/skills/tk/SKILL.md", Agents: []string{"kiro"}}}},
		{"both installed", ".claude/skills", ".kiro/skills", []string{"claude-code", "kiro"},
			[]skill.Copy{{Path: ".claude/skills/tk/SKILL.md", Agents: []string{"claude-code", "kiro"}}}},
		{"none installed", ".kiro/skills", ".claude/skills", nil,
			[]skill.Copy{{Path: ".claude/skills/tk/SKILL.md"}}},
		{"two roots of one agent", ".agents/skills", ".codex/skills", []string{"codex"},
			[]skill.Copy{{Path: ".agents/skills/tk/SKILL.md", Agents: []string{"codex"}}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := newEnv(t, tt.installed...)
			writeFile(t, home(env, tt.target+"/tk/SKILL.md"), testText, 0o644)
			if err := os.MkdirAll(filepath.Dir(home(env, tt.link)), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(home(env, tt.target), home(env, tt.link)); err != nil {
				t.Fatal(err)
			}
			for i := range tt.want {
				tt.want[i].Path = home(env, tt.want[i].Path)
			}
			got, err := newSkill(t).List(env, skill.Global)
			if err != nil || !reflect.DeepEqual(got, tt.want) {
				t.Errorf("List = %+v, %v; want %+v", got, err, tt.want)
			}
		})
	}
}

func TestListEmpty(t *testing.T) {
	for name, installed := range map[string][]string{"no copies": {"claude-code"}, "no agents": nil} {
		t.Run(name, func(t *testing.T) {
			got, err := newSkill(t).List(newEnv(t, installed...), skill.Global)
			if err != nil || len(got) != 0 {
				t.Errorf("List = %+v, %v; want empty and nil", got, err)
			}
		})
	}
}

// TestListOmitsForeignCopies locks List to the ownership rule Install and
// Uninstall apply, so list never reports a copy they refuse.
func TestListOmitsForeignCopies(t *testing.T) {
	tests := []struct {
		name  string
		plant func(t *testing.T, dir string)
	}{
		{"other name", func(t *testing.T, dir string) {
			writeFile(t, filepath.Join(dir, "SKILL.md"), "---\nname: webctl\n---\n", 0o644)
		}},
		{"no frontmatter", func(t *testing.T, dir string) {
			writeFile(t, filepath.Join(dir, "SKILL.md"), "# tk\n", 0o644)
		}},
		{"symlinked skill dir", func(t *testing.T, dir string) {
			if runtime.GOOS == "windows" {
				t.Skip("symlinks need privileges on Windows")
			}
			target := filepath.Join(t.TempDir(), "tk")
			writeFile(t, filepath.Join(target, "SKILL.md"), testText, 0o644)
			if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, dir); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := newEnv(t, "claude-code")
			tt.plant(t, home(env, ".claude/skills/tk"))
			got, err := newSkill(t).List(env, skill.Global)
			if err != nil || len(got) != 0 {
				t.Errorf("List = %+v, %v; want empty and nil", got, err)
			}
		})
	}
}

// requireNoAccess checks that err is the coded permission error for path.
func requireNoAccess(t *testing.T, op string, err error, path string) {
	t.Helper()
	var pathErr *fs.PathError
	if !errors.Is(err, skill.ErrNoAccess) || !errors.Is(err, fs.ErrPermission) || !errors.As(err, &pathErr) || pathErr.Path != path {
		t.Fatalf("%s error = %v, want ErrNoAccess for %s", op, err, path)
	}
	p := fault.Payload(err)
	if p.Code != fault.CodePermissionDenied.String() || p.Exit() != fault.ExitPermission || !strings.Contains(p.Message, path) || p.Fix == "" {
		t.Errorf("%s payload = %+v, want PERMISSION_DENIED naming %s, with a fix", op, p, path)
	}
}

func TestListReportsUninspectableDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("directory modes do not refuse reads on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory modes")
	}
	env := newEnv(t, "claude-code")
	dir := home(env, ".claude/skills/tk")
	writeFile(t, filepath.Join(dir, "SKILL.md"), testText, 0o644)
	if err := os.Chmod(dir, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	got, err := newSkill(t).List(env, skill.Global)
	if len(got) != 0 {
		t.Errorf("List = %+v, want no copies", got)
	}
	requireNoAccess(t, "List", err, dir)
}

// An unreadable SKILL.md is ErrNoAccess from List and Uninstall, and still
// matches the file system's own error.
func TestUnreadableCopyIsNoAccess(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file modes do not refuse reads on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root ignores file modes")
	}
	env := newEnv(t, "claude-code")
	file := home(env, ".claude/skills/tk/SKILL.md")
	writeFile(t, file, testText, 0o000)
	t.Cleanup(func() { _ = os.Chmod(file, 0o644) })
	s := newSkill(t)
	_, listErr := s.List(env, skill.Global)
	_, uninstallErr := s.Uninstall(env, skill.Global, nil)
	for name, err := range map[string]error{"List": listErr, "Uninstall": uninstallErr} {
		requireNoAccess(t, name, err, file)
	}
}
