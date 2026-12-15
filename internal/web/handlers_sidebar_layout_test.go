package web

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/blackpaw-studio/leo/internal/devices"
	"github.com/blackpaw-studio/leo/internal/observe"
	"github.com/blackpaw-studio/leo/internal/sidebarlayout"
)

const (
	layoutIDA = "5C1E0000-0000-4000-8000-00000000000A"
	layoutIDB = "9A0B0000-0000-4000-8000-00000000000B"
)

func newSidebarServer(t *testing.T) (*Server, *sidebarlayout.Store) {
	t.Helper()
	store, err := sidebarlayout.Open(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	s := newTokenSplitServer(t)
	s.sidebarLayout = store
	return s, store
}

type layoutEnvelope struct {
	OK    bool   `json:"ok"`
	Code  string `json:"code"`
	Error string `json:"error"`
	Data  struct {
		Rev      int                     `json:"rev"`
		Sections []sidebarlayout.Section `json:"sections"`
	} `json:"data"`
}

func decodeLayout(t *testing.T, body string) layoutEnvelope {
	t.Helper()
	var env layoutEnvelope
	if err := json.Unmarshal([]byte(body), &env); err != nil {
		t.Fatalf("decoding %s: %v", body, err)
	}
	return env
}

func putLayout(t *testing.T, s *Server, token, body string) (int, string) {
	t.Helper()
	w := chatRequest(t, s, http.MethodPut, "/api/v1/sidebar/layout", token, body)
	return w.Code, w.Body.String()
}

func TestSidebarLayoutPut_StaleRev409CarriesCurrentLayout(t *testing.T) {
	s, store := newSidebarServer(t)
	if _, err := store.Put(0, []sidebarlayout.Section{{ID: layoutIDA, Name: "Pinned", Density: "rows", Agents: []string{"a"}}}, nil); err != nil {
		t.Fatal(err)
	}

	code, body := putLayout(t, s, testAPIToken, `{"base_rev":0,"sections":[]}`)

	if code != http.StatusConflict {
		t.Fatalf("status = %d %s, want 409", code, body)
	}
	env := decodeLayout(t, body)
	if env.OK || env.Code != "conflict" || env.Error != "stale base_rev" {
		t.Fatalf("envelope = %s", body)
	}
	if env.Data.Rev != 1 || len(env.Data.Sections) != 1 || env.Data.Sections[0].Name != "Pinned" {
		t.Fatalf("409 data = %+v, want the stored layout", env.Data)
	}
}

func TestSidebarLayoutGet_EmptyIsRevZeroWithSectionsArray(t *testing.T) {
	s, _ := newSidebarServer(t)
	w := chatRequest(t, s, http.MethodGet, "/api/v1/sidebar/layout", testAPIToken, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d %s", w.Code, w.Body)
	}
	if got := strings.TrimSpace(w.Body.String()); got != `{"ok":true,"data":{"rev":0,"sections":[]}}` {
		t.Fatalf("body = %s", got)
	}
}

func TestSidebarLayoutPut_StoresAndReturnsTheNewRevision(t *testing.T) {
	s, store := newSidebarServer(t)
	body := `{"base_rev":0,"sections":[{"id":"` + layoutIDA + `","name":" Assistants ","density":"tiles","agents":["home","health"]},{"id":"` + layoutIDB + `","name":"Pinned","density":"rows","agents":[]}]}`

	code, raw := putLayout(t, s, testAPIToken, body)

	if code != http.StatusOK {
		t.Fatalf("status = %d %s", code, raw)
	}
	env := decodeLayout(t, raw)
	if !env.OK || env.Data.Rev != 1 || env.Data.Sections[0].Name != "Assistants" || len(env.Data.Sections) != 2 {
		t.Fatalf("response = %s", raw)
	}
	if got := store.Get(); got.Rev != 1 || strings.Join(got.Sections[0].Agents, ",") != "home,health" {
		t.Fatalf("stored = %+v", got)
	}
	w := chatRequest(t, s, http.MethodGet, "/api/v1/sidebar/layout", testAPIToken, "")
	if got := decodeLayout(t, w.Body.String()); got.Data.Rev != 1 || len(got.Data.Sections) != 2 {
		t.Fatalf("GET after PUT = %s", w.Body)
	}
}

func TestSidebarLayoutPut_InvalidBodiesAre400InvalidLayout(t *testing.T) {
	dup := `{"base_rev":0,"sections":[{"id":"` + layoutIDA + `","name":"a","density":"rows","agents":["x"]},{"id":"` + layoutIDB + `","name":"b","density":"rows","agents":["x"]}]}`
	cases := map[string]string{
		"duplicate agent":  dup,
		"bad density":      `{"base_rev":0,"sections":[{"id":"` + layoutIDA + `","name":"a","density":"grid","agents":[]}]}`,
		"non-uuid id":      `{"base_rev":0,"sections":[{"id":"nope","name":"a","density":"rows","agents":[]}]}`,
		"unknown field":    `{"base_rev":0,"sections":[],"extra":1}`,
		"unknown nested":   `{"base_rev":0,"sections":[{"id":"` + layoutIDA + `","name":"a","density":"rows","agents":[],"color":"red"}]}`,
		"missing sections": `{"base_rev":0}`,
		"null sections":    `{"base_rev":0,"sections":null}`,
		"missing base_rev": `{"sections":[]}`,
		"negative rev":     `{"base_rev":-1,"sections":[]}`,
		"malformed":        `{"base_rev":`,
		"empty body":       ``,
		"oversize":         `{"base_rev":0,"sections":[{"id":"` + layoutIDA + `","name":"a","density":"rows","agents":["` + strings.Repeat("x", 70<<10) + `"]}]}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			s, store := newSidebarServer(t)
			code, raw := putLayout(t, s, testAPIToken, body)
			if code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400", code)
			}
			env := decodeLayout(t, raw)
			if env.OK || env.Code != "invalid_layout" || env.Error == "" {
				t.Fatalf("envelope = %s", raw)
			}
			if store.Get().Rev != 0 {
				t.Fatal("an invalid PUT stored a layout")
			}
		})
	}
}

func TestSidebarLayoutRoutesTakeOperatorOrDeviceTokens(t *testing.T) {
	s, _ := newSidebarServer(t)
	devs := devices.NewStore(filepath.Join(t.TempDir(), "state"), nil)
	s.devices = devs
	pairing, _, err := devs.NewPairingCode()
	if err != nil {
		t.Fatal(err)
	}
	_, deviceToken, err := devs.Pair(pairing, "phone")
	if err != nil {
		t.Fatal(err)
	}

	body := `{"base_rev":0,"sections":[]}`
	for _, tc := range []struct {
		token string
		want  int
	}{{"", http.StatusUnauthorized}, {testAgentToken, http.StatusForbidden}, {testAPIToken, http.StatusOK}, {deviceToken, http.StatusOK}} {
		if w := chatRequest(t, s, http.MethodGet, "/api/v1/sidebar/layout", tc.token, ""); w.Code != tc.want {
			t.Errorf("GET token %q: %d, want %d", tc.token, w.Code, tc.want)
		}
		code, _ := putLayout(t, s, tc.token, body)
		wantPut := tc.want
		if tc.want == http.StatusOK && tc.token != "" {
			// Both writers share rev 0, so only the first lands; a stale
			// second PUT is a 409, which still proves the token passed.
			if code != http.StatusOK && code != http.StatusConflict {
				t.Errorf("PUT token %q: %d", tc.token, code)
			}
			continue
		}
		if code != wantPut {
			t.Errorf("PUT token %q: %d, want %d", tc.token, code, wantPut)
		}
	}
}

func TestSidebarLayoutRoutes_503WithoutAStore(t *testing.T) {
	s := newTokenSplitServer(t)
	if w := chatRequest(t, s, http.MethodGet, "/api/v1/sidebar/layout", testAPIToken, ""); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET = %d, want 503", w.Code)
	}
	if code, _ := putLayout(t, s, testAPIToken, `{"base_rev":0,"sections":[]}`); code != http.StatusServiceUnavailable {
		t.Fatalf("PUT = %d, want 503", code)
	}
}

// The layout's GET refuses the agent token, so its event stays off that
// token's stream too.
func TestSidebarLayoutEventIsOperatorOnly(t *testing.T) {
	if !isOperatorOnlyEvent(observe.EventSidebarLayoutChanged) {
		t.Fatal("sidebar_layout_changed reaches non-operator streams")
	}
}

func TestSidebarLayoutPut_OmittedSortKeepsStoredAndBogusIs400(t *testing.T) {
	s, _ := newSidebarServer(t)
	code, body := putLayout(t, s, testAPIToken, `{"base_rev":0,"sections":[{"id":"`+layoutIDA+`","name":"A","density":"rows","agents":[],"sort":"name"}]}`)
	if code != http.StatusOK {
		t.Fatalf("seed = %d %s", code, body)
	}

	code, body = putLayout(t, s, testAPIToken, `{"base_rev":1,"sections":[{"id":"`+layoutIDA+`","name":"A","density":"rows","agents":[]},{"id":"`+layoutIDB+`","name":"B","density":"rows","agents":[]}]}`)
	if code != http.StatusOK {
		t.Fatalf("put = %d %s", code, body)
	}
	env := decodeLayout(t, body)
	if env.Data.Sections[0].Sort != "name" || env.Data.Sections[1].Sort != "manual" {
		t.Fatalf("sorts = %q, %q; body %s", env.Data.Sections[0].Sort, env.Data.Sections[1].Sort, body)
	}

	code, body = putLayout(t, s, testAPIToken, `{"base_rev":2,"sections":[{"id":"`+layoutIDA+`","name":"A","density":"rows","agents":[],"sort":"bogus"}]}`)
	if code != http.StatusBadRequest || decodeLayout(t, body).Code != "invalid_layout" {
		t.Fatalf("bogus = %d %s, want 400 invalid_layout", code, body)
	}
}

func TestSidebarLayoutPut_StyleSemantics(t *testing.T) {
	s, _ := newSidebarServer(t)
	sec := func(id, density, extra string) string {
		return `{"id":"` + id + `","name":"S","density":"` + density + `","agents":[]` + extra + `}`
	}
	put := func(rev int, sections ...string) layoutEnvelope {
		t.Helper()
		code, body := putLayout(t, s, testAPIToken, `{"base_rev":`+strconv.Itoa(rev)+`,"sections":[`+strings.Join(sections, ",")+`]}`)
		if code != http.StatusOK {
			t.Fatalf("PUT = %d: %s", code, body)
		}
		return decodeLayout(t, body)
	}
	put(0, sec(layoutIDA, "rows", `,"style":"focus"`), sec(layoutIDB, "rows", `,"style":"focus"`))

	// (a) omitted keeps, (b) omitted + density change clears, (c) new id gets "".
	got := put(1, sec(layoutIDA, "rows", ""), sec(layoutIDB, "tiles", ""), sec("11110000-0000-4000-8000-00000000000C", "rows", ""))
	for i, want := range []string{"focus", "", ""} {
		if got.Data.Sections[i].Style != want {
			t.Errorf("section %d style = %q, want %q", i, got.Data.Sections[i].Style, want)
		}
	}

	// (d) explicit "" clears.
	put(2, sec(layoutIDA, "rows", `,"style":"focus"`))
	if got := put(3, sec(layoutIDA, "rows", `,"style":""`)); got.Data.Sections[0].Style != "" {
		t.Errorf("explicit empty style = %q, want cleared", got.Data.Sections[0].Style)
	}

	// (e) bad token is 400, (f) unknown field still rejected.
	code, body := putLayout(t, s, testAPIToken, `{"base_rev":4,"sections":[`+sec(layoutIDA, "rows", `,"style":"Bad"`)+`]}`)
	if env := decodeLayout(t, body); code != http.StatusBadRequest || env.Code != "invalid_layout" {
		t.Errorf("bad style: %d %s", code, body)
	}
	code, _ = putLayout(t, s, testAPIToken, `{"base_rev":4,"sections":[`+sec(layoutIDA, "rows", `,"bogus":1`)+`]}`)
	if code != http.StatusBadRequest {
		t.Errorf("unknown field: %d, want 400", code)
	}
}

func TestSidebarLayoutGet_LegacySectionEmitsEmptyStyle(t *testing.T) {
	s, store := newSidebarServer(t)
	if _, err := store.Put(0, []sidebarlayout.Section{{ID: layoutIDA, Name: "P", Density: "rows"}}, nil); err != nil {
		t.Fatal(err)
	}
	w := chatRequest(t, s, http.MethodGet, "/api/v1/sidebar/layout", testAPIToken, "")
	if !strings.Contains(w.Body.String(), `"style":""`) {
		t.Fatalf("GET lacks style: %s", w.Body.String())
	}
}

func TestSidebarLayout_HideStopped(t *testing.T) {
	s, store := newSidebarServer(t)
	sec := func(id, extra string) string {
		return `{"id":"` + id + `","name":"S","density":"rows","agents":[]` + extra + `}`
	}
	put := func(rev int, sections ...string) (int, string) {
		return putLayout(t, s, testAPIToken, `{"base_rev":`+strconv.Itoa(rev)+`,"sections":[`+strings.Join(sections, ",")+`]}`)
	}
	get := func() string {
		return chatRequest(t, s, http.MethodGet, "/api/v1/sidebar/layout", testAPIToken, "").Body.String()
	}
	hidden := func(i int) bool { return decodeLayout(t, get()).Data.Sections[i].HideStopped }

	// (a) never set: always emitted, as false.
	if code, body := put(0, sec(layoutIDA, ""), sec(layoutIDB, `,"hide_stopped":true`)); code != http.StatusOK {
		t.Fatalf("PUT = %d: %s", code, body)
	}
	if n := strings.Count(get(), `"hide_stopped":false`); n != 1 {
		t.Errorf("GET has %d hide_stopped:false, want 1: %s", n, get())
	}
	if !hidden(1) {
		t.Error("hide_stopped:true not stored")
	}

	// (b) omitted keeps the stored value.
	if code, body := put(1, sec(layoutIDA, ""), sec(layoutIDB, "")); code != http.StatusOK || !strings.Contains(body, `"hide_stopped":true`) {
		t.Fatalf("PUT omitting = %d %s, want stored true kept", code, body)
	}
	if !hidden(1) {
		t.Error("omitted hide_stopped cleared the stored value")
	}

	// (d) the 409 body carries the field.
	code, body := put(0, sec(layoutIDB, `,"hide_stopped":false`))
	if code != http.StatusConflict || !strings.Contains(body, `"hide_stopped":true`) || !strings.Contains(body, `"hide_stopped":false`) {
		t.Errorf("409 = %d %s, want hide_stopped on every section", code, body)
	}
	if !store.Get().Sections[1].HideStopped {
		t.Error("stale PUT changed hide_stopped")
	}

	// (c) explicit false clears.
	if code, _ := put(2, sec(layoutIDA, ""), sec(layoutIDB, `,"hide_stopped":false`)); code != http.StatusOK {
		t.Fatal("PUT false failed")
	}
	if hidden(1) {
		t.Error("explicit false did not clear")
	}

	// Non-boolean is rejected.
	if code, _ := put(3, sec(layoutIDA, `,"hide_stopped":"yes"`)); code != http.StatusBadRequest {
		t.Errorf("string hide_stopped = %d, want 400", code)
	}
}

func TestSidebarStore_HideStoppedSurvivesReload(t *testing.T) {
	dir := t.TempDir()
	st, err := sidebarlayout.Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Put(0, []sidebarlayout.Section{{ID: layoutIDA, Name: "A", Density: "rows", HideStopped: true}}, nil); err != nil {
		t.Fatal(err)
	}
	re, err := sidebarlayout.Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !re.Get().Sections[0].HideStopped {
		t.Error("hide_stopped lost across reload")
	}
}
