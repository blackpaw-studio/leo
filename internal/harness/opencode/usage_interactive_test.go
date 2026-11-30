package opencode

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/blackpaw-studio/leo/internal/harness"
)

const testSession = "ses_test1"

// step is one finished assistant step as opencode stores it.
type step struct {
	id, msg, session string
	at               time.Time
	model            string
	input, output    int64
	reasoning        int64
	cacheRead        int64
	cacheWrite       int64
}

// newOpencodeDB builds a database from opencode's real DDL (testdata/
// opencode_schema.sql, taken from opencode 1.19.5) and returns its data dir.
func newOpencodeDB(t *testing.T, steps ...step) string {
	t.Helper()
	dir := t.TempDir()
	ddl, err := os.ReadFile("testdata/opencode_schema.sql")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "opencode"), 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, "opencode", "opencode.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(string(ddl)); err != nil {
		t.Fatal(err)
	}
	for _, s := range steps {
		insertStep(t, db, s)
	}
	return dir
}

func insertStep(t *testing.T, db *sql.DB, s step) {
	t.Helper()
	ms := s.at.UnixMilli()
	msg := fmt.Sprintf(`{"role":"assistant","modelID":%q,"providerID":"lmstudio","cost":0}`, s.model)
	if _, err := db.Exec("INSERT OR IGNORE INTO message (id, session_id, time_created, time_updated, data) VALUES (?,?,?,?,?)", s.msg, s.session, ms, ms, msg); err != nil {
		t.Fatal(err)
	}
	part := fmt.Sprintf(`{"reason":"stop","type":"step-finish","tokens":{"total":0,"input":%d,"output":%d,"reasoning":%d,"cache":{"write":%d,"read":%d}},"cost":0}`,
		s.input, s.output, s.reasoning, s.cacheWrite, s.cacheRead)
	if _, err := db.Exec("INSERT INTO part (id, message_id, session_id, time_created, time_updated, data) VALUES (?,?,?,?,?,?)", s.id, s.msg, s.session, ms, ms, part); err != nil {
		t.Fatal(err)
	}
}

func readOpencode(t *testing.T, dir, session string, since time.Time) (harness.InteractiveUsage, error) {
	t.Helper()
	return Opencode{}.InteractiveUsage(context.Background(), harness.UsageRef{SessionID: session, AgentDir: filepath.Join(dir, "opencode")}, since)
}

var t0 = time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)

func TestInteractiveUsage(t *testing.T) {
	steps := []step{
		{id: "prt_1", msg: "msg_1", session: testSession, at: t0, model: "qwen/a", input: 100, output: 10, reasoning: 5, cacheRead: 1000, cacheWrite: 20},
		{id: "prt_2", msg: "msg_2", session: testSession, at: t0.Add(10 * time.Minute), model: "qwen/b", input: 50, output: 7, cacheRead: 2000},
		{id: "prt_3", msg: "msg_3", session: "ses_other", at: t0.Add(time.Minute), model: "other", input: 9999, output: 9999},
	}

	t.Run("totals the session's finished steps and reports the last one's model and input", func(t *testing.T) {
		got, err := readOpencode(t, newOpencodeDB(t, steps...), testSession, time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		u := got.Usage
		if u == nil || *u.InputTokens != 100+1000+20+50+2000 || *u.OutputTokens != 10+5+7 {
			t.Fatalf("usage = %+v", u)
		}
		if u.CostUSD != nil {
			t.Fatalf("cost = %v; opencode records none, so it must stay unknown", *u.CostUSD)
		}
		if got.Model != "qwen/b" || got.LastInputTokens == nil || *got.LastInputTokens != 2050 {
			t.Fatalf("model=%q last=%v", got.Model, got.LastInputTokens)
		}
	})

	t.Run("since keeps only steps finished after it", func(t *testing.T) {
		got, err := readOpencode(t, newOpencodeDB(t, steps...), testSession, t0.Add(5*time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		if *got.Usage.OutputTokens != 7 || *got.Usage.InputTokens != 2050 {
			t.Fatalf("usage = %+v", got.Usage)
		}
	})

	t.Run("a session with no steps has no usage and no error", func(t *testing.T) {
		got, err := readOpencode(t, newOpencodeDB(t, steps...), "ses_empty", time.Time{})
		if err != nil || got.Usage != nil {
			t.Fatalf("got %+v err %v", got, err)
		}
	})

	t.Run("a step without token counts marks the total incomplete", func(t *testing.T) {
		dir := newOpencodeDB(t, steps...)
		db, err := sql.Open("sqlite", filepath.Join(dir, "opencode", "opencode.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = db.Close() }()
		if _, err := db.Exec(`INSERT INTO part VALUES ('prt_x','msg_1',?,?,?,'{"type":"step-finish","reason":"stop"}')`, testSession, t0.UnixMilli(), t0.UnixMilli()); err != nil {
			t.Fatal(err)
		}
		got, err := readOpencode(t, dir, testSession, time.Time{})
		if err != nil || !got.Usage.Incomplete {
			t.Fatalf("got %+v err %v", got.Usage, err)
		}
	})

	t.Run("a missing database is not-exist and is not created", func(t *testing.T) {
		dir := t.TempDir()
		if _, err := readOpencode(t, dir, testSession, time.Time{}); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("err = %v", err)
		}
		if _, err := os.Stat(filepath.Join(dir, "opencode", "opencode.db")); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("reader created the database: %v", err)
		}
	})

	t.Run("a schema it does not know is an error, not a panic or a zero", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, "opencode"), 0o700); err != nil {
			t.Fatal(err)
		}
		db, err := sql.Open("sqlite", filepath.Join(dir, "opencode", "opencode.db"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec("CREATE TABLE unrelated (x)"); err != nil {
			t.Fatal(err)
		}
		_ = db.Close()
		got, err := readOpencode(t, dir, testSession, time.Time{})
		if err == nil || got.Usage != nil {
			t.Fatalf("got %+v err %v", got, err)
		}
	})

	t.Run("the data dir comes from the env when the ref has none", func(t *testing.T) {
		dir := newOpencodeDB(t, steps...)
		ref := harness.UsageRef{SessionID: testSession, Env: map[string]string{"XDG_DATA_HOME": dir}}
		got, err := Opencode{}.InteractiveUsage(context.Background(), ref, time.Time{})
		if err != nil || got.Usage == nil {
			t.Fatalf("got %+v err %v", got, err)
		}
	})
}
