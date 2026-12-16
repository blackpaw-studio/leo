package web

import (
	"net/http"
	"reflect"
	"testing"
)

const schemaOptionsYAML = `defaults:
  model: sonnet
templates:
  t1:
    model: opus
  t2:
    model: haiku
delegation:
  active_profile: a
  roles:
    coder:
      use_for: writing code
  profiles:
    a:
      roles:
        coder:
          template: t1
    b:
      roles:
        coder:
          template: t2
`

// optionValues returns the select option values of a field in a resource.
func optionValues(t *testing.T, doc schemaDocument, resource, key string) []string {
	t.Helper()
	for _, r := range doc.Resources {
		if r.Key != resource {
			continue
		}
		for _, f := range r.Fields {
			if f.Key == key {
				var out []string
				for _, o := range f.Options {
					out = append(out, o.Value)
				}
				return out
			}
		}
	}
	t.Fatalf("field %s.%s not in schema", resource, key)
	return nil
}

func TestConfigSchemaOptionsComeFromLiveConfig(t *testing.T) {
	h := newNoDelegationHarness(t, schemaOptionsYAML)
	doc := h.schemaDoc()

	if got, want := optionValues(t, doc, "templates", "delegation_profile"), []string{"", "a", "b"}; !reflect.DeepEqual(got, want) {
		t.Errorf("delegation_profile options = %v, want %v", got, want)
	}
}

func TestConfigSchemaOptionsFollowConfigChanges(t *testing.T) {
	h := newNoDelegationHarness(t, schemaOptionsYAML)
	_ = h.schemaDoc()

	res := h.do(http.MethodPost, "/config/delegation/profiles", liveRev(t, h), map[string]any{"name": "c"})
	wantStatus(t, res, http.StatusCreated)

	got := optionValues(t, h.schemaDoc(), "templates", "delegation_profile")
	if want := []string{"", "a", "b", "c"}; !reflect.DeepEqual(got, want) {
		t.Errorf("after add, delegation_profile options = %v, want %v", got, want)
	}
}
