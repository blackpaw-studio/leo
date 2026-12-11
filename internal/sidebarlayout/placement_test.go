package sidebarlayout

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestPlaceAgents_CreatesMissingSectionAtTheEnd(t *testing.T) {
	s, pub, _ := openStore(t)
	mustPut(t, s, 0, sec(idA, "Pinned", DensityRows, "a"))

	res, err := s.PlaceAgents([]PlaceRequest{{Agent: "incident-db", Section: "Incident"}})

	if err != nil {
		t.Fatal(err)
	}
	got := s.Get()
	if got.Rev != 2 || len(got.Sections) != 2 {
		t.Fatalf("layout = %+v, want rev 2 with 2 sections", got)
	}
	created := got.Sections[1]
	if created.Name != "Incident" || created.Density != DensityRows || created.Style != "" || created.Sort != SortManual ||
		!reflect.DeepEqual(created.Agents, []string{"incident-db"}) || !uuidPattern.MatchString(created.ID) {
		t.Fatalf("created section = %+v", created)
	}
	want := PlaceResult{Placed: []PlacedAgent{{Agent: "incident-db", Section: "Incident"}}, CreatedSections: []string{"Incident"}}
	if !reflect.DeepEqual(res, want) {
		t.Fatalf("result = %+v, want %+v", res, want)
	}
	if ev := pub.payloads(); len(ev) != 2 || ev[1].Rev != 2 {
		t.Fatalf("events = %+v, want a second sidebar_layout_changed at rev 2", ev)
	}
}

func TestPlaceAgents_JoinsAnExistingSectionCaseInsensitively(t *testing.T) {
	s, _, _ := openStore(t)
	mustPut(t, s, 0, sec(idA, "Incident", DensityTiles, "one"))

	res, err := s.PlaceAgents([]PlaceRequest{{Agent: "two", Section: "incident"}})

	if err != nil {
		t.Fatal(err)
	}
	got := s.Get()
	if len(got.Sections) != 1 || got.Sections[0].Name != "Incident" || !reflect.DeepEqual(got.Sections[0].Agents, []string{"one", "two"}) {
		t.Fatalf("layout = %+v, want two joined to the stored Incident section", got)
	}
	if len(res.CreatedSections) != 0 || res.Placed[0].Section != "Incident" {
		t.Fatalf("result = %+v, want the stored name and no created section", res)
	}
}

func TestPlaceAgents_AlreadyGroupedChangesNothing(t *testing.T) {
	s, pub, _ := openStore(t)
	mustPut(t, s, 0, sec(idA, "Pinned", DensityRows, "a"))

	res, err := s.PlaceAgents([]PlaceRequest{{Agent: "a", Section: "Incident"}})

	if err != nil {
		t.Fatal(err)
	}
	if got := s.Get(); got.Rev != 1 || len(got.Sections) != 1 {
		t.Fatalf("layout = %+v, want it untouched", got)
	}
	if len(res.Placed) != 0 || len(res.CreatedSections) != 0 {
		t.Fatalf("result = %+v, want empty", res)
	}
	if n := len(pub.payloads()); n != 1 {
		t.Fatalf("%d events, want only the setup one", n)
	}
}

func TestPlaceAgents_BatchIsOneRevisionAndCreatesASectionOnce(t *testing.T) {
	s, pub, _ := openStore(t)

	res, err := s.PlaceAgents([]PlaceRequest{
		{Agent: "a", Section: "Incident"},
		{Agent: "b", Section: "incident"},
		{Agent: "c", Section: "Ops"},
		{Agent: "a", Section: "Ops"}, // already placed earlier in this batch
	})

	if err != nil {
		t.Fatal(err)
	}
	got := s.Get()
	if got.Rev != 1 || len(got.Sections) != 2 || len(pub.payloads()) != 1 {
		t.Fatalf("layout = %+v, %d events; want one revision and one event", got, len(pub.payloads()))
	}
	if !reflect.DeepEqual(got.Sections[0].Agents, []string{"a", "b"}) || !reflect.DeepEqual(got.Sections[1].Agents, []string{"c"}) {
		t.Fatalf("sections = %+v", got.Sections)
	}
	if !reflect.DeepEqual(res.CreatedSections, []string{"Incident", "Ops"}) || len(res.Placed) != 3 {
		t.Fatalf("result = %+v", res)
	}
}

func TestPlaceAgents_EmptyBatchIsANoOp(t *testing.T) {
	s, pub, _ := openStore(t)
	res, err := s.PlaceAgents(nil)
	if err != nil || s.Get().Rev != 0 || len(pub.payloads()) != 0 {
		t.Fatalf("err=%v rev=%d events=%d, want nothing", err, s.Get().Rev, len(pub.payloads()))
	}
	if res.Placed == nil || res.CreatedSections == nil {
		t.Fatalf("result = %+v, want non-nil slices", res)
	}
}

func TestPlaceAgents_WriteFailureLeavesMemoryUnchanged(t *testing.T) {
	s, pub, home := openStore(t)
	mustPut(t, s, 0, sec(idA, "Pinned", DensityRows, "a"))
	if err := os.RemoveAll(filepath.Join(home, "state")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "state"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	_, err := s.PlaceAgents([]PlaceRequest{{Agent: "b", Section: "Incident"}})

	if err == nil {
		t.Fatal("want a write error")
	}
	if got := s.Get(); got.Rev != 1 || len(got.Sections) != 1 {
		t.Fatalf("a failed write changed the layout: %+v", got)
	}
	if n := len(pub.payloads()); n != 1 {
		t.Fatalf("%d events, want only the setup one", n)
	}
}

func TestPlaceAgents_TooManySectionsIsAValidationError(t *testing.T) {
	s, _, _ := openStore(t)
	var full []Section
	for i := 0; i < MaxSections; i++ {
		full = append(full, sec(uuidN(i+1), "S"+pad5(i), DensityRows))
	}
	mustPut(t, s, 0, full...)

	_, err := s.PlaceAgents([]PlaceRequest{{Agent: "a", Section: "One more"}})

	var verr *ValidationError
	if !errors.As(err, &verr) {
		t.Fatalf("err = %v, want *ValidationError", err)
	}
	if got := s.Get(); got.Rev != 1 || len(got.Sections) != MaxSections {
		t.Fatalf("layout changed: rev %d, %d sections", got.Rev, len(got.Sections))
	}
}

func TestPlaceAgents_TrimsTheSectionName(t *testing.T) {
	s, _, _ := openStore(t)
	if _, err := s.PlaceAgents([]PlaceRequest{{Agent: "a", Section: "  Incident "}}); err != nil {
		t.Fatal(err)
	}
	if name := s.Get().Sections[0].Name; name != "Incident" || strings.TrimSpace(name) != name {
		t.Fatalf("name = %q", name)
	}
}
