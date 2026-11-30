package pi

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/blackpaw-studio/leo/internal/harness"
)

func TestForkArgs(t *testing.T) {
	base := []string{"--approve", "-e", "/x/leo-turns.ts", "--agent-dir", "/ov"}
	for _, tc := range []struct {
		name       string
		args       []string
		src, newID string
		want       []string
	}{
		{"pinned fork id", base, "src-1", "new-1", append(slices.Clone(base), "--fork", "src-1", "--session-id", "new-1")},
		{"fork id discovered later", base, "src-1", "", append(slices.Clone(base), "--fork", "src-1")},
		{"replaces a stored session", append(slices.Clone(base), "--session-id", "old"), "src-1", "new-1", append(slices.Clone(base), "--fork", "src-1", "--session-id", "new-1")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := (Pi{}).ForkArgs(tc.args, tc.src, tc.newID); !slices.Equal(got, tc.want) {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// The supervisor refreshes argv from the (still empty) id store before a
// copy's first launch: the pending fork must survive it, or the copy starts
// blank. Only a discovered fork id replaces it.
func TestRefreshKeepsACopysPendingFork(t *testing.T) {
	first := []string{"--approve", "--agent-dir", "/ov", "--fork", "src-1"}
	if got := refreshSessionArgs(first, ""); !slices.Equal(got, first) {
		t.Fatalf("refresh before discovery = %q, want the pending fork %q", got, first)
	}
}

// After a copy's first launch the stored fork id takes over: a restart must
// resume the fork, never fork the source again.
func TestRefreshDropsTheForkOfACopysFirstLaunch(t *testing.T) {
	first := []string{"--approve", "--agent-dir", "/ov", "--fork", "src-1"}
	if got := refreshSessionArgs(first, "fork-id"); !slices.Equal(got, []string{"--approve", "--agent-dir", "/ov", "--session-id", "fork-id"}) {
		t.Fatalf("got %q", got)
	}
}

func TestSessionRoot(t *testing.T) {
	if got := (Pi{}).SessionRoot(map[string]string{"PI_CODING_AGENT_DIR": "/custom/agent", "HOME": "/h"}); got != "/custom/agent" {
		t.Fatalf("with PI_CODING_AGENT_DIR: %q", got)
	}
	if got := (Pi{}).SessionRoot(map[string]string{"HOME": "/h"}); got != "/h/.pi/agent" {
		t.Fatalf("from HOME: %q", got)
	}
}

func TestSessionDirName(t *testing.T) {
	for in, want := range map[string]string{
		"/private/tmp/pispk.AUhn/ws": "--private-tmp-pispk.AUhn-ws--",
		`/a b/c:d\e`:                 "--a b-c-d-e--",
	} {
		if got := sessionDirName(in); got != want {
			t.Errorf("sessionDirName(%q) = %q, want %q", in, got, want)
		}
	}
}

// sessionBody is a session file's entries after its header.
const sessionBody = `{"type":"model_change","id":"61b7f5d2","parentId":null,"provider":"fake","modelId":"echo"}` + "\n"

// writeSession places a session file the way pi names it, its header
// naming the source workspace.
func writeSession(t *testing.T, root, cwdDir, id string) string {
	t.Helper()
	rel := filepath.Join("sessions", cwdDir, "2026-11-30T01-22-14-444Z_"+id+".jsonl")
	path := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	header := `{"type":"session","version":3,"id":"` + id + `","timestamp":"2026-11-30T01:22:14.444Z","cwd":"/src/ws"}`
	if err := os.WriteFile(path, []byte(header+"\n"+sessionBody), 0o600); err != nil {
		t.Fatal(err)
	}
	return rel
}

func TestSessionFilesAndTranscript(t *testing.T) {
	root := t.TempDir()
	want := writeSession(t, root, "--src-ws--", "01a22a0f-5141-76b2-bffc-6e779e1c7e71")
	writeSession(t, root, "--src-ws--", "01a22a0f-0000-76b2-bffc-6e779e1c7e71")
	got, err := (Pi{}).SessionFiles(root, "/src/ws", []string{"01a22a0f-5141-76b2-bffc-6e779e1c7e71", "missing"})
	if err != nil || !slices.Equal(got, []string{want}) {
		t.Fatalf("SessionFiles = %q, %v; want [%q]", got, err, want)
	}
	if searched, found := (Pi{}).Transcript(root, "/src/ws", "01a22a0f-5141-76b2-bffc-6e779e1c7e71"); !found || searched != filepath.Join(root, "sessions") {
		t.Fatalf("Transcript = %q, %v", searched, found)
	}
	if _, found := (Pi{}).Transcript(root, "/src/ws", "missing"); found {
		t.Fatal("found a session that does not exist")
	}
	if got, err := (Pi{}).SessionFiles(t.TempDir(), "/src/ws", []string{"x"}); err != nil || len(got) != 0 {
		t.Fatalf("empty store: %q, %v", got, err)
	}
}

// A moved session lands under the source cwd's directory, but pi resumes
// --session-id only within the current cwd's (it would silently start an
// empty session with that id), so FinishReceive re-homes it there.
func TestFinishReceiveRehomesAMovedSession(t *testing.T) {
	root := t.TempDir()
	const id = "01a22a0f-5141-76b2-bffc-6e779e1c7e71"
	sent := filepath.Join(root, writeSession(t, root, "--src-ws--", id))
	ws := t.TempDir()
	real, err := filepath.EvalSymlinks(ws)
	if err != nil {
		t.Fatal(err)
	}
	mc := harness.MoveContext{Env: map[string]string{"PI_CODING_AGENT_DIR": root}, Workspace: ws, SessionIDs: []string{id}}
	if err := (Pi{}).FinishReceive(context.Background(), mc, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	landed := filepath.Join(root, "sessions", sessionDirName(real), filepath.Base(sent))
	if _, err := os.Stat(landed); err != nil {
		t.Fatalf("session not under the receiving workspace: %v", err)
	}
	assertSessionCwd(t, landed, id, real)
	if _, err := os.Stat(sent); !os.IsNotExist(err) {
		t.Fatalf("a move must not leave a second copy of the session behind (stat err %v)", err)
	}
	// Receiving again is a no-op.
	if err := (Pi{}).FinishReceive(context.Background(), mc, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(landed); err != nil {
		t.Fatalf("second receive lost the session: %v", err)
	}
}

// A copy forks with --fork <src>, which pi resolves across every project, so
// the source's session stays where it is: re-homing would leave two
// sessions with one id on a same-host copy.
func TestFinishReceiveLeavesACopysSourceSessionInPlace(t *testing.T) {
	root := t.TempDir()
	const id = "01a22a0f-5141-76b2-bffc-6e779e1c7e71"
	sent := filepath.Join(root, writeSession(t, root, "--src-ws--", id))
	mc := harness.MoveContext{Env: map[string]string{"PI_CODING_AGENT_DIR": root}, Workspace: t.TempDir(), SessionIDs: []string{id}, Copy: true}
	if err := (Pi{}).FinishReceive(context.Background(), mc, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if got, _ := (Pi{}).SessionFiles(root, "", []string{id}); len(got) != 1 {
		t.Fatalf("sessions with the source id = %q, want only the original", got)
	}
	if _, err := os.Stat(sent); err != nil {
		t.Fatal(err)
	}
}

// pi 1.7.0 reopens a session in its header's cwd, so a moved session's
// header must name the receiving workspace, with its other fields and
// entries intact.
func assertSessionCwd(t *testing.T, path, id, cwd string) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	head, rest, _ := strings.Cut(string(b), "\n")
	var header map[string]any
	if err := json.Unmarshal([]byte(head), &header); err != nil {
		t.Fatalf("header %q: %v", head, err)
	}
	want := map[string]any{"type": "session", "version": float64(3), "id": id, "timestamp": "2026-11-30T01:22:14.444Z", "cwd": cwd}
	if !reflect.DeepEqual(header, want) {
		t.Fatalf("header = %v, want %v", header, want)
	}
	if rest != sessionBody {
		t.Fatalf("entries = %q, want %q", rest, sessionBody)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v, %v; want 0600", info.Mode(), err)
	}
}

// A receive cut short after the rename leaves the file in place with the
// source's cwd; receiving again finishes the job.
func TestFinishReceiveRewritesAnAlreadyRehomedSession(t *testing.T) {
	root := t.TempDir()
	ws := t.TempDir()
	real, err := filepath.EvalSymlinks(ws)
	if err != nil {
		t.Fatal(err)
	}
	const id = "01a22a0f-5141-76b2-bffc-6e779e1c7e71"
	landed := filepath.Join(root, writeSession(t, root, sessionDirName(real), id))
	mc := harness.MoveContext{Env: map[string]string{"PI_CODING_AGENT_DIR": root}, Workspace: ws, SessionIDs: []string{id}}
	if err := (Pi{}).FinishReceive(context.Background(), mc, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	assertSessionCwd(t, landed, id, real)
}
