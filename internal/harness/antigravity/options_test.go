package antigravity

import (
	"reflect"
	"testing"

	"github.com/blackpaw-studio/leo/internal/harness/schematest"
)

func TestDecodeOptions(t *testing.T) {
	tests := []struct {
		name    string
		raw     map[string]any
		want    Options
		wantErr string
	}{
		{name: "nil map", raw: nil, want: Options{}},
		{name: "mode accept-edits", raw: map[string]any{"mode": "accept-edits"}, want: Options{Mode: "accept-edits"}},
		{name: "mode auto", raw: map[string]any{"mode": "auto"}, want: Options{Mode: "auto"}},
		{name: "mode plan", raw: map[string]any{"mode": "plan"}, want: Options{Mode: "plan"}},
		{name: "skip_permissions", raw: map[string]any{"skip_permissions": true}, want: Options{SkipPermissions: true}},
		{name: "add_dirs any list", raw: map[string]any{"add_dirs": []any{"/a", "/b"}}, want: Options{AddDirs: []string{"/a", "/b"}}},
		{name: "add_dirs string list", raw: map[string]any{"add_dirs": []string{"/a"}}, want: Options{AddDirs: []string{"/a"}}},
		{name: "bad mode", raw: map[string]any{"mode": "yolo"}, wantErr: `mode "yolo" is not valid (use accept-edits, auto, or plan)`},
		{name: "mode wrong type", raw: map[string]any{"mode": 3}, wantErr: `option "mode" must be a string, got int`},
		{name: "skip_permissions wrong type", raw: map[string]any{"skip_permissions": "yes"}, wantErr: `option "skip_permissions" must be a bool, got string`},
		{name: "add_dirs wrong type", raw: map[string]any{"add_dirs": "/a"}, wantErr: `option "add_dirs" must be a list of strings, got string`},
		{name: "add_dirs non-string entry", raw: map[string]any{"add_dirs": []any{"/a", 5}}, wantErr: `option "add_dirs" must be a list of strings, got int at index 1`},
		{name: "add_dirs empty entry", raw: map[string]any{"add_dirs": []any{""}}, wantErr: `option "add_dirs" entry 0 is empty`},
		{name: "unknown key", raw: map[string]any{"foo": 1}, wantErr: `unknown option "foo" (valid: mode, skip_permissions, add_dirs)`},
		{name: "first bad key wins", raw: map[string]any{"zzz": 1, "mode": "nope"}, wantErr: `mode "nope" is not valid (use accept-edits, auto, or plan)`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Antigravity{}.DecodeOptions(tt.raw)
			if tt.wantErr != "" {
				if err == nil || err.Error() != tt.wantErr {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("got %#v, want %#v", got, tt.want)
			}
		})
	}
}

func TestOptionsSchemaMatchesDecodeOptions(t *testing.T) {
	schematest.Run(t, Antigravity{}, optionKeys, nil)
}
