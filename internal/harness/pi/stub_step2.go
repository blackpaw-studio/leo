package pi

import (
	"errors"
	"io"

	"github.com/blackpaw-studio/leo/internal/harness"
)

var errNotYet = errors.New("pi: not implemented yet")

func (Pi) Args(harness.LaunchSpec) ([]string, error)         { return nil, errNotYet }
func (Pi) SessionArgs(harness.SessionState) []string         { return nil }
func (Pi) ParseEvents(io.Reader) (harness.Result, error)     { return harness.Result{}, errNotYet }
func (Pi) Env(harness.LaunchSpec) (map[string]string, error) { return nil, nil }
func (Pi) Driver() harness.SessionDriver                     { return nil }
