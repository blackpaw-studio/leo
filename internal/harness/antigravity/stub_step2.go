package antigravity

import (
	"errors"

	"github.com/blackpaw-studio/leo/internal/harness"
)

var errNotYet = errors.New("antigravity: not implemented yet")

func (Antigravity) Env(harness.LaunchSpec) (map[string]string, error) { return nil, nil }
func (Antigravity) Driver() harness.SessionDriver                     { return nil }
