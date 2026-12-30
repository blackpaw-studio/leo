package codexapp

import (
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/blackpaw-studio/leo/internal/codexapp/apptest"
)

func openLog(t *testing.T, l Launch) *os.File {
	t.Helper()
	f, err := l.OpenLog()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f
}

func fileMode(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Mode().Perm()
}

func TestServerLogIsPrivateAndOutlivesItsLaunch(t *testing.T) {
	l := newTestLaunch(t, apptest.SocketDir(t))
	f := openLog(t, l)
	if _, err := f.WriteString("why it crashed\n"); err != nil {
		t.Fatal(err)
	}
	if got := fileMode(t, l.LogPath()); got != 0o600 {
		t.Errorf("log mode = %o, want 600", got)
	}
	if got := fileMode(t, l.Dir+"/logs"); got != 0o700 {
		t.Errorf("log dir mode = %o, want 700", got)
	}
	if err := l.unlink(); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(l.LogPath()); err != nil || string(data) != "why it crashed\n" {
		t.Errorf("log after the launch's files went = %q, %v", data, err)
	}
}

func TestPruneLogsKeepsOnlyTheNewestDeadLaunchesLogs(t *testing.T) {
	dir := apptest.SocketDir(t)
	launches := make([]Launch, keptLogs+3)
	old := time.Now().Add(-time.Hour)
	for i := range launches {
		l := newTestLaunch(t, dir)
		launches[i] = l
		openLog(t, l)
		at := old.Add(time.Duration(i) * time.Minute)
		if err := os.Chtimes(l.LogPath(), at, at); err != nil {
			t.Fatal(err)
		}
		// The oldest is still running: its files are there.
		if i == 0 {
			if err := os.WriteFile(l.LockPath(), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	last := newTestLaunch(t, dir)
	openLog(t, last)
	if err := last.PruneLogs(); err != nil {
		t.Fatal(err)
	}

	var kept []int
	for i, l := range launches {
		if _, err := os.Stat(l.LogPath()); err == nil {
			kept = append(kept, i)
		}
	}
	want := []int{0} // live
	for i := len(launches) - (keptLogs - 1); i < len(launches); i++ {
		want = append(want, i)
	}
	if !slices.Equal(kept, want) {
		t.Errorf("kept logs %v, want %v", kept, want)
	}
	if _, err := os.Stat(last.LogPath()); err != nil {
		t.Errorf("the new log: %v", err)
	}
}

func TestTrimLogKeepsTheEndOfAnOversizedLog(t *testing.T) {
	l := newTestLaunch(t, apptest.SocketDir(t))
	f := openLog(t, l)
	read := func() string {
		data, err := os.ReadFile(l.LogPath())
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	write := func(s string) {
		if _, err := f.WriteString(s); err != nil {
			t.Fatal(err)
		}
	}

	write("short\n")
	if err := TrimLog(f, 100); err != nil || read() != "short\n" {
		t.Fatalf("a log under the limit changed: %q, %v", read(), err)
	}
	write(strings.Repeat("x", 200) + "the last error\n")
	if err := TrimLog(f, 100); err != nil {
		t.Fatal(err)
	}
	write("next\n")
	got := read()
	if len(got) > 100 || !strings.HasSuffix(got, "the last error\nnext\n") {
		t.Errorf("trimmed log = %q", got)
	}
}
