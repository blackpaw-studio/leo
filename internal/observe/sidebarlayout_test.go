package observe

import (
	"encoding/json"
	"slices"
	"testing"
)

func TestFeaturesAdvertiseSidebarLayout(t *testing.T) {
	if !slices.Contains(Features(), FeatureSidebarLayout) || FeatureSidebarLayout != "sidebar_layout" {
		t.Fatalf("Features() = %v, want sidebar_layout", Features())
	}
}

func TestSidebarLayoutChangedWireShape(t *testing.T) {
	if EventSidebarLayoutChanged != "sidebar_layout_changed" {
		t.Fatalf("event name = %q", EventSidebarLayoutChanged)
	}
	p := &SidebarLayoutChangedPayload{Rev: 8, Sections: []SidebarSection{
		{ID: "5C1E0000-0000-4000-8000-000000000000", Name: "Assistants", Density: "tiles", Agents: []string{"home", "health"}, Sort: "name"},
	}}
	p.stamp(1234, busNow())
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]json.RawMessage
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"seq", "at", "rev", "sections"} {
		if _, ok := got[key]; !ok {
			t.Errorf("payload %s lacks %q", raw, key)
		}
	}
	if string(got["sections"]) != `[{"id":"5C1E0000-0000-4000-8000-000000000000","name":"Assistants","density":"tiles","agents":["home","health"],"sort":"name","style":"","hide_stopped":false}]` {
		t.Errorf("sections = %s", got["sections"])
	}
}
