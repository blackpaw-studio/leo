package pi

import (
	"fmt"
	"path/filepath"

	"github.com/blackpaw-studio/leo/internal/harness"
)

// EnvSessionFile names the file leo's extension writes the session id to at
// session start; the driver's id discovery reads it back.
const EnvSessionFile = "LEO_PI_SESSION_FILE"

// Env prepares the launch's files (overlay agent dir; the extension for an
// interactive launch) and returns the env the extension reads. Every launch
// path calls Env after Args, so this is where the files are written.
func (Pi) Env(spec harness.LaunchSpec) (map[string]string, error) {
	opts, ok := spec.Options.(Options)
	if !ok {
		return nil, fmt.Errorf("pi: spec.Options is %T, want pi.Options", spec.Options)
	}
	identity, err := launchIdentity(spec, opts)
	if err != nil {
		return nil, err
	}
	dir, err := overlayDir(identity)
	if err != nil {
		return nil, err
	}
	if err := ensureOverlay(dir, opts.LeoMCP, spec.ReadOnly != nil); err != nil {
		return nil, err
	}
	if spec.Kind != harness.KindAgent {
		return nil, nil
	}
	if _, err := ensureExtension(); err != nil {
		return nil, err
	}
	return map[string]string{EnvSessionFile: filepath.Join(dir, sessionFileName)}, nil
}
