package turns

import (
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/blackpaw-studio/leo/internal/git/gittest"
	"github.com/blackpaw-studio/leo/internal/testenv"
)

// fixtureGitEnv is testenv.Git's, set once for the binary instead of with
// t.Setenv, so tests can run in parallel. It only reaches the git the tests
// run themselves: the package under test drops every GIT_* variable.
var fixtureGitEnv = map[string]string{
	"GIT_CONFIG_GLOBAL":   "/dev/null",
	"GIT_CONFIG_NOSYSTEM": "1",
	"GIT_AUTHOR_NAME":     "Leo Test",
	"GIT_AUTHOR_EMAIL":    "test@example.com",
	"GIT_COMMITTER_NAME":  "Leo Test",
	"GIT_COMMITTER_EMAIL": "test@example.com",
	"GIT_CONFIG_COUNT":    "1",
	"GIT_CONFIG_KEY_0":    "protocol.file.allow",
	"GIT_CONFIG_VALUE_0":  "always",
}

// TestMain points HOME at a temp dir so tests never touch the developer's
// real ~/.claude.json, ~/.claude/, ~/.codex or ~/.leo (issue #203).
func TestMain(m *testing.M) {
	for k, v := range fixtureGitEnv {
		_ = os.Setenv(k, v)
	}
	os.Exit(testenv.Main(m))
}

var templateRepo struct {
	once sync.Once
	dir  string
}

// newRepo makes <tmp>/repo with a.txt, b.txt and a .gitignore ignoring
// ignored.log, committed on main, by copying one repo built per binary.
func newRepo(t *testing.T) string {
	t.Helper()
	templateRepo.once.Do(func() {
		home, err := os.UserHomeDir() // testenv's, removed with it
		if err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(home, "template-repo")
		gittest.Run(t, home, "init", "-q", "-b", "main", dir)
		if err := os.RemoveAll(filepath.Join(dir, ".git", "hooks")); err != nil {
			t.Fatal(err)
		}
		// Every ref update is a full disk flush otherwise.
		gittest.Run(t, dir, "config", "core.fsync", "none")
		gittest.Write(t, filepath.Join(dir, "a.txt"), "a\n")
		gittest.Write(t, filepath.Join(dir, "b.txt"), "b\n")
		gittest.Write(t, filepath.Join(dir, ".gitignore"), "ignored.log\n")
		gittest.Run(t, dir, "add", ".")
		gittest.Run(t, dir, "commit", "-qm", "init")
		templateRepo.dir = dir
	})
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir = filepath.Join(dir, "repo")
	if err := gittest.CopyDir(templateRepo.dir, dir); err != nil {
		t.Fatal(err)
	}
	return dir
}
