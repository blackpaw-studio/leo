package codex

import (
	"reflect"
	"testing"

	"github.com/blackpaw-studio/leo/internal/harness"
)

func TestOptionAppServerEnvOnlyForSupervisedAgents(t *testing.T) {
	on := Options{AppServer: true}
	tests := []struct {
		name string
		spec harness.LaunchSpec
		want map[string]string
	}{
		{"agent", harness.LaunchSpec{Kind: harness.KindAgent, Options: on}, map[string]string{AppServerEnv: "1"}},
		{"unset", harness.LaunchSpec{Kind: harness.KindAgent, Options: Options{}}, nil},
		{"task", harness.LaunchSpec{Kind: harness.KindTask, Options: on}, nil},
		{"dispatch", harness.LaunchSpec{Kind: harness.KindAgent, Dispatched: true, Options: on}, nil},
		{"no options", harness.LaunchSpec{Kind: harness.KindAgent}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Codex{}.Env(tt.spec)
			if err != nil {
				t.Fatalf("Env() error = %v", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Env() = %v, want %v", got, tt.want)
			}
		})
	}
}

// The mode travels only as env: turning the option on must not move argv.
func TestOptionAppServerLeavesArgsUntouched(t *testing.T) {
	for _, spec := range argvMatrix(t) {
		off := spec
		opts := spec.Options.(Options)
		opts.AppServer = true
		spec.Options = opts
		want, err := Codex{}.Args(off)
		if err != nil {
			t.Fatalf("Args(off) error = %v", err)
		}
		got, err := Codex{}.Args(spec)
		if err != nil {
			t.Fatalf("Args(on) error = %v", err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("Args changed with app_server on:\n on  %q\n off %q", got, want)
		}
	}
}
