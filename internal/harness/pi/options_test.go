package pi

import (
	"reflect"
	"testing"

	"github.com/blackpaw-studio/leo/internal/harness/schematest"
)

func TestDecodeOptionsAcceptsEmpty(t *testing.T) {
	for _, raw := range []map[string]any{nil, {}} {
		got, err := Pi{}.DecodeOptions(raw)
		if err != nil {
			t.Fatalf("DecodeOptions(%v): %v", raw, err)
		}
		if !reflect.DeepEqual(got, Options{}) {
			t.Fatalf("got %#v, want zero Options", got)
		}
	}
}

func TestDecodeOptionsRejectsUnknownKey(t *testing.T) {
	_, err := Pi{}.DecodeOptions(map[string]any{"permission": "allow"})
	want := `unknown option "permission" (pi takes no harness_options)`
	if err == nil || err.Error() != want {
		t.Fatalf("err = %v, want %q", err, want)
	}
}

func TestOptionsSchemaMatchesDecodeOptions(t *testing.T) {
	schematest.Run(t, Pi{}, nil, nil)
}
