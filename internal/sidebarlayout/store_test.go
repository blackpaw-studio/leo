package sidebarlayout

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/blackpaw-studio/leo/internal/observe"
)

const (
	idA = "5C1E0000-0000-4000-8000-00000000000A"
	idB = "9A0B0000-0000-4000-8000-00000000000B"
	idC = "11110000-0000-4000-8000-00000000000C"
)

type recordingPublisher struct {
	mu     sync.Mutex
	events []observe.Event
}

func (p *recordingPublisher) Publish(ev observe.Event) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.events = append(p.events, ev)
}

func (p *recordingPublisher) payloads() []*observe.SidebarLayoutChangedPayload {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []*observe.SidebarLayoutChangedPayload
	for _, ev := range p.events {
		if ev.Type != observe.EventSidebarLayoutChanged {
			continue
		}
		out = append(out, ev.Payload.(*observe.SidebarLayoutChangedPayload))
	}
	return out
}

func openStore(t *testing.T) (*Store, *recordingPublisher, string) {
	t.Helper()
	home := t.TempDir()
	pub := &recordingPublisher{}
	s, err := Open(home, pub)
	if err != nil {
		t.Fatal(err)
	}
	return s, pub, home
}

func sec(id, name, density string, agents ...string) Section {
	return Section{ID: id, Name: name, Density: density, Agents: agents}
}

func mustPut(t *testing.T, s *Store, base int, sections ...Section) Layout {
	t.Helper()
	l, err := s.Put(base, sections, nil)
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	return l
}

func TestStore_PutStaleBaseRevReturnsConflictWithCurrent(t *testing.T) {
	s, pub, _ := openStore(t)
	mustPut(t, s, 0, sec(idA, "Pinned", DensityRows, "a"))
	current := mustPut(t, s, 1, sec(idA, "Pinned", DensityRows, "a", "b"))

	_, err := s.Put(1, []Section{sec(idA, "Other", DensityRows)}, nil)

	var conflict *ConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("err = %v, want *ConflictError", err)
	}
	if conflict.Current.Rev != current.Rev || len(conflict.Current.Sections[0].Agents) != 2 {
		t.Fatalf("conflict carries %+v, want the stored layout %+v", conflict.Current, current)
	}
	if got := s.Get(); got.Rev != 2 || got.Sections[0].Name != "Pinned" {
		t.Fatalf("a refused put changed the layout: %+v", got)
	}
	if n := len(pub.payloads()); n != 2 {
		t.Fatalf("events = %d, want 2 (a refused put publishes nothing)", n)
	}
}

func TestStore_NeverStoredIsRevZeroWithEmptySections(t *testing.T) {
	s, _, _ := openStore(t)
	l := s.Get()
	if l.Rev != 0 || l.Sections == nil || len(l.Sections) != 0 {
		t.Fatalf("Get = %+v, want rev 0 and non-nil empty sections", l)
	}
}

func TestStore_FirstPutAgainstEmptyStoresRevOneAndBumpsByOne(t *testing.T) {
	s, _, _ := openStore(t)
	first := mustPut(t, s, 0, sec(idA, "Pinned", DensityRows))
	second := mustPut(t, s, 1, sec(idA, "Pinned", DensityRows), sec(idB, "Assistants", DensityTiles))
	if first.Rev != 1 || second.Rev != 2 {
		t.Fatalf("revs = %d, %d, want 1, 2", first.Rev, second.Rev)
	}
}

func TestStore_PersistsAcrossOpen(t *testing.T) {
	s, _, home := openStore(t)
	mustPut(t, s, 0, sec(idA, "Assistants", DensityTiles, "home", "health"))

	reopened, err := Open(home, &recordingPublisher{})
	if err != nil {
		t.Fatal(err)
	}
	got := reopened.Get()
	if got.Rev != 1 || got.Sections[0].Name != "Assistants" || strings.Join(got.Sections[0].Agents, ",") != "home,health" {
		t.Fatalf("reopened = %+v", got)
	}
	info, err := os.Stat(filepath.Join(home, "state", "sidebar_layout.json"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v, want 0600", info.Mode().Perm())
	}
}

func TestStore_OpenRefusesACorruptFile(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, "state"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "state", "sidebar_layout.json"), []byte("{nope"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(home, nil); err == nil {
		t.Fatal("Open accepted a corrupt layout file")
	}
}

func TestStore_PutTrimsNamesAndNormalizesNilAgents(t *testing.T) {
	s, _, _ := openStore(t)
	l := mustPut(t, s, 0, Section{ID: idA, Name: "  Pinned \n", Density: DensityRows})
	if l.Sections[0].Name != "Pinned" {
		t.Fatalf("name = %q, want trimmed", l.Sections[0].Name)
	}
	if l.Sections[0].Agents == nil {
		t.Fatal("agents = nil, want []")
	}
}

func TestStore_PutPublishesTheWholeLayout(t *testing.T) {
	s, pub, _ := openStore(t)
	mustPut(t, s, 0, sec(idA, "Pinned", DensityRows, "a"))
	evs := pub.payloads()
	if len(evs) != 1 || evs[0].Rev != 1 || len(evs[0].Sections) != 1 || evs[0].Sections[0].Agents[0] != "a" {
		t.Fatalf("events = %+v", evs)
	}
}

func TestStore_PutRejectsInvalidLayoutsWithoutStoring(t *testing.T) {
	long := strings.Repeat("x", MaxNameLength+1)
	tooManySections := make([]Section, MaxSections+1)
	for i := range tooManySections {
		tooManySections[i] = sec(uuidN(i), "s", DensityRows)
	}
	var many []string
	for i := 0; i <= MaxAgents; i++ {
		many = append(many, "agent"+uuidN(i))
	}
	spread := []Section{sec(idA, "a", DensityRows, many[:MaxAgents/2]...), sec(idB, "b", DensityRows, many[MaxAgents/2:]...)}

	cases := map[string][]Section{
		"empty id":           {sec("", "n", DensityRows)},
		"non-uuid id":        {sec("not-a-uuid", "n", DensityRows)},
		"duplicate ids":      {sec(idA, "a", DensityRows), sec(idA, "b", DensityRows)},
		"duplicate ids case": {sec(idA, "a", DensityRows), sec(strings.ToLower(idA), "b", DensityRows)},
		"empty name":         {sec(idA, "   ", DensityRows)},
		"name too long":      {sec(idA, long, DensityRows)},
		"unknown density":    {sec(idA, "n", "grid")},
		"empty density":      {sec(idA, "n", "")},
		"empty agent":        {sec(idA, "n", DensityRows, " ")},
		"padded agent":       {sec(idA, "n", DensityRows, " foo")},
		"trailing pad agent": {sec(idA, "n", DensityRows, "foo\n")},
		"agent in two":       {sec(idA, "a", DensityRows, "x"), sec(idB, "b", DensityRows, "x")},
		"agent twice in one": {sec(idA, "a", DensityRows, "x", "x")},
		"too many sections":  tooManySections,
		"too many agents":    spread,
	}
	for name, sections := range cases {
		t.Run(name, func(t *testing.T) {
			s, pub, _ := openStore(t)
			_, err := s.Put(0, sections, nil)
			var invalid *ValidationError
			if !errors.As(err, &invalid) {
				t.Fatalf("err = %v, want *ValidationError", err)
			}
			if s.Get().Rev != 0 || len(pub.payloads()) != 0 {
				t.Fatalf("an invalid put stored or published something")
			}
		})
	}
}

func TestValidate_AcceptsTheLimitsAndUnknownAgentNames(t *testing.T) {
	var agents []string
	for i := 0; i < MaxAgents; i++ {
		agents = append(agents, "agent"+uuidN(i))
	}
	sections := []Section{sec(idA, strings.Repeat("é", MaxNameLength), DensityTiles, agents...)}
	if err := Validate(sections); err != nil {
		t.Fatalf("Validate at the limits = %v", err)
	}
}

func TestStore_RemoveAgentPrunesAndBumpsRev(t *testing.T) {
	s, pub, _ := openStore(t)
	mustPut(t, s, 0, sec(idA, "Pinned", DensityRows, "a", "b"), sec(idB, "Other", DensityTiles, "c"))

	if err := s.RemoveAgent("b"); err != nil {
		t.Fatal(err)
	}

	got := s.Get()
	if got.Rev != 2 || strings.Join(got.Sections[0].Agents, ",") != "a" || len(got.Sections) != 2 {
		t.Fatalf("after prune = %+v", got)
	}
	evs := pub.payloads()
	if len(evs) != 2 || evs[1].Rev != 2 || len(evs[1].Sections[0].Agents) != 1 {
		t.Fatalf("events = %+v", evs)
	}
}

func TestStore_RemoveAgentInNoSectionIsANoOpWithoutEvent(t *testing.T) {
	s, pub, _ := openStore(t)
	mustPut(t, s, 0, sec(idA, "Pinned", DensityRows, "a"))

	if err := s.RemoveAgent("ghost"); err != nil {
		t.Fatal(err)
	}

	if s.Get().Rev != 1 || len(pub.payloads()) != 1 {
		t.Fatalf("rev = %d, events = %d, want 1 and 1", s.Get().Rev, len(pub.payloads()))
	}
}

func TestStore_RenameAgentKeepsSectionAndPosition(t *testing.T) {
	s, pub, _ := openStore(t)
	mustPut(t, s, 0, sec(idA, "Pinned", DensityRows, "a", "b", "c"))

	if err := s.RenameAgent("b", "bee"); err != nil {
		t.Fatal(err)
	}

	got := s.Get()
	if got.Rev != 2 || strings.Join(got.Sections[0].Agents, ",") != "a,bee,c" {
		t.Fatalf("after rename = %+v", got)
	}
	if evs := pub.payloads(); len(evs) != 2 || evs[1].Rev != 2 {
		t.Fatalf("events = %+v", evs)
	}
}

func TestStore_RenameAgentNotInAnySectionIsANoOp(t *testing.T) {
	s, pub, _ := openStore(t)
	mustPut(t, s, 0, sec(idA, "Pinned", DensityRows, "a"))

	if err := s.RenameAgent("ghost", "other"); err != nil {
		t.Fatal(err)
	}

	if s.Get().Rev != 1 || len(pub.payloads()) != 1 {
		t.Fatal("a rename of an unlisted agent changed the layout")
	}
}

// A stale entry under the new name must not leave the agent in two sections.
func TestStore_RenameOntoAStaleEntryKeepsAtMostOneMembership(t *testing.T) {
	s, _, _ := openStore(t)
	mustPut(t, s, 0, sec(idA, "Pinned", DensityRows, "a"), sec(idB, "Other", DensityRows, "bee"))

	if err := s.RenameAgent("a", "bee"); err != nil {
		t.Fatal(err)
	}

	got := s.Get()
	if err := Validate(got.Sections); err != nil {
		t.Fatalf("layout invalid after rename: %v", err)
	}
	if strings.Join(got.Sections[0].Agents, ",") != "bee" || len(got.Sections[1].Agents) != 0 {
		t.Fatalf("after rename = %+v", got)
	}
}

func TestStore_PutDoesNotMutateOrAliasTheCallersSections(t *testing.T) {
	s, _, _ := openStore(t)
	in := []Section{{ID: idA, Name: " Pinned ", Density: DensityRows}}
	agents := []string{"a"}
	in = append(in, Section{ID: idB, Name: "Other", Density: DensityRows, Agents: agents})
	mustPut(t, s, 0, in...)
	agents[0] = "mutated"
	if in[0].Name != " Pinned " || in[0].Agents != nil {
		t.Fatalf("Put modified the caller's sections: %+v", in[0])
	}
	if got := s.Get(); got.Sections[1].Agents[0] != "a" {
		t.Fatalf("store aliases the caller's agents: %+v", got)
	}
}

func TestStore_GetReturnsACopy(t *testing.T) {
	s, _, _ := openStore(t)
	mustPut(t, s, 0, sec(idA, "Pinned", DensityRows, "a"))
	l := s.Get()
	l.Sections[0].Agents[0] = "mutated"
	l.Sections[0].Name = "mutated"
	if got := s.Get(); got.Sections[0].Agents[0] != "a" || got.Sections[0].Name != "Pinned" {
		t.Fatalf("Get aliases the stored layout: %+v", got)
	}
}

func TestStore_ConcurrentPutsOneWinsPerRevision(t *testing.T) {
	s, _, _ := openStore(t)
	var wg sync.WaitGroup
	var mu sync.Mutex
	wins := 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := s.Put(0, []Section{sec(idC, "n", DensityRows)}, nil); err == nil {
				mu.Lock()
				wins++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if wins != 1 || s.Get().Rev != 1 {
		t.Fatalf("wins = %d, rev = %d, want 1 and 1", wins, s.Get().Rev)
	}
}

func TestStore_NilPublisherIsSafe(t *testing.T) {
	s, err := Open(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	mustPut(t, s, 0, sec(idA, "Pinned", DensityRows, "a"))
	if err := s.RemoveAgent("a"); err != nil {
		t.Fatal(err)
	}
}

// uuidN is a distinct, valid UUID per n.
func uuidN(n int) string {
	return strings.ToUpper(strings.Replace("00000000-0000-4000-8000-0000000XXXXX", "XXXXX", pad5(n), 1))
}

func pad5(n int) string {
	const digits = "0123456789"
	b := []byte("00000")
	for i := 4; i >= 0 && n > 0; i-- {
		b[i] = digits[n%10]
		n /= 10
	}
	return string(b)
}

func TestObserver_PrunesAndRenamesThroughTheStore(t *testing.T) {
	s, _, _ := openStore(t)
	mustPut(t, s, 0, sec(idA, "Pinned", DensityRows, "a", "b"))
	o := Observer{Store: s}

	o.AgentRenamed("a", "alpha")
	o.AgentRemoved("b")

	if got := s.Get(); got.Rev != 3 || strings.Join(got.Sections[0].Agents, ",") != "alpha" {
		t.Fatalf("layout = %+v", got)
	}
}

func TestObserver_ReportsAFailedWrite(t *testing.T) {
	s, _, home := openStore(t)
	mustPut(t, s, 0, sec(idA, "Pinned", DensityRows, "a"))
	if err := os.RemoveAll(filepath.Join(home, "state")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "state"), nil, 0o600); err != nil { // a file where the dir should be
		t.Fatal(err)
	}
	var logged []string
	o := Observer{Store: s, Logf: func(f string, a ...any) { logged = append(logged, f) }}

	o.AgentRemoved("a")

	if len(logged) != 1 {
		t.Fatalf("logged = %v, want one report", logged)
	}
	if got := s.Get(); got.Rev != 1 || len(got.Sections[0].Agents) != 1 {
		t.Fatalf("a failed write changed the layout: %+v", got)
	}
}

func TestValidateRejectsUnknownSort(t *testing.T) {
	s := sec(idA, "Pinned", DensityRows)
	s.Sort = "bogus"

	err := Validate([]Section{s})

	var ve *ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("err = %v, want *ValidationError", err)
	}
}

func TestOpenReadsMissingSortAsManual(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, "state")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	old := `{"rev":1,"sections":[{"id":"` + idA + `","name":"Pinned","density":"rows","agents":["a"]}]}`
	if err := os.WriteFile(filepath.Join(dir, "sidebar_layout.json"), []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}

	s, err := Open(home, nil)
	if err != nil {
		t.Fatal(err)
	}

	if got := s.Get().Sections[0].Sort; got != SortManual {
		t.Fatalf("sort = %q, want manual", got)
	}
}

func TestPutUnsetSortKeepsStoredValueOrDefaultsManual(t *testing.T) {
	s, _, _ := openStore(t)
	named := sec(idA, "Pinned", DensityRows)
	named.Sort = SortName
	mustPut(t, s, 0, named)

	// Same id (different case) with sort unset keeps name; new id gets manual.
	got := mustPut(t, s, 1, sec(strings.ToLower(idA), "Pinned", DensityRows), sec(idB, "Other", DensityRows))

	if got.Sections[0].Sort != SortName {
		t.Fatalf("existing section sort = %q, want name", got.Sections[0].Sort)
	}
	if got.Sections[1].Sort != SortManual {
		t.Fatalf("new section sort = %q, want manual", got.Sections[1].Sort)
	}
}

func TestValidateStyleToken(t *testing.T) {
	for _, style := range []string{"", "focus", "cards-2"} {
		s := sec(idA, "Pinned", DensityRows)
		s.Style = style
		if err := Validate([]Section{s}); err != nil {
			t.Errorf("style %q rejected: %v", style, err)
		}
	}
	for _, style := range []string{"Focus", "1x", "a_b", strings.Repeat("a", 25)} {
		s := sec(idA, "Pinned", DensityRows)
		s.Style = style
		var ve *ValidationError
		if err := Validate([]Section{s}); !errors.As(err, &ve) {
			t.Errorf("style %q: err = %v, want *ValidationError", style, err)
		}
	}
}

func styled(id, density, style string) Section {
	s := sec(id, "S", density)
	s.Style = style
	return s
}

func TestPutStyleFill(t *testing.T) {
	s, _, _ := openStore(t)
	mustPut(t, s, 0, styled(idA, DensityRows, "focus"), styled(idB, DensityRows, "focus"))

	got := mustPut(t, s, 1,
		sec(strings.ToLower(idA), "S", DensityRows), // omitted, same density: keep
		sec(idB, "S", DensityTiles),                 // omitted, density changed: clear
		sec(idC, "S", DensityRows),                  // new id: ""
	)

	for i, want := range []string{"focus", "", ""} {
		if got.Sections[i].Style != want {
			t.Errorf("section %d style = %q, want %q", i, got.Sections[i].Style, want)
		}
	}
}

func TestPutExplicitEmptyStyleClears(t *testing.T) {
	s, _, _ := openStore(t)
	mustPut(t, s, 0, styled(idA, DensityRows, "focus"))

	got, err := s.Put(1, []Section{sec(idA, "S", DensityRows)}, []bool{true})
	if err != nil {
		t.Fatal(err)
	}
	if got.Sections[0].Style != "" {
		t.Fatalf("style = %q, want cleared", got.Sections[0].Style)
	}
}

func TestOpenReadsMissingStyleAsEmptyAndEmitsIt(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, "state")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	old := `{"rev":1,"sections":[{"id":"` + idA + `","name":"Pinned","density":"rows","agents":["a"],"sort":"manual"}]}`
	if err := os.WriteFile(filepath.Join(dir, "sidebar_layout.json"), []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := Open(home, nil)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(s.Get())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"style":""`) {
		t.Fatalf("encoded layout lacks style: %s", data)
	}
}

func TestRemoveAndRenameAgentKeepStyle(t *testing.T) {
	s, _, _ := openStore(t)
	in := styled(idA, DensityTiles, "focus")
	in.Agents = []string{"a", "b"}
	mustPut(t, s, 0, in)

	if err := s.RenameAgent("a", "z"); err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveAgent("b"); err != nil {
		t.Fatal(err)
	}
	if got := s.Get().Sections[0].Style; got != "focus" {
		t.Fatalf("style = %q, want focus", got)
	}
}

func TestStore_ChangedEventAlwaysCarriesHideStopped(t *testing.T) {
	s, pub, _ := openStore(t)
	if _, err := s.Put(0, []Section{{ID: "11110000-0000-4000-8000-00000000000A", Name: "A", Density: "rows"}}, nil); err != nil {
		t.Fatal(err)
	}
	ps := pub.payloads()
	if len(ps) != 1 {
		t.Fatalf("got %d events, want 1", len(ps))
	}
	raw, err := json.Marshal(ps[0])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"hide_stopped":false`) {
		t.Errorf("event %s lacks hide_stopped", raw)
	}
}
