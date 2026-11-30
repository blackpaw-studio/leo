package antigravity

import (
	"errors"
	"io"

	"github.com/blackpaw-studio/leo/internal/harness"
)

var errNotYet = errors.New("antigravity: not implemented yet")

func (Antigravity) Args(harness.LaunchSpec) ([]string, error)         { return nil, errNotYet }
func (Antigravity) SessionArgs(harness.SessionState) []string         { return nil }
func (Antigravity) ParseEvents(io.Reader) (harness.Result, error)     { return harness.Result{}, errNotYet }
func (Antigravity) Env(harness.LaunchSpec) (map[string]string, error) { return nil, nil }
func (Antigravity) Driver() harness.SessionDriver                     { return nil }
