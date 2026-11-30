package pi

import (
	"errors"
	"io"

	"github.com/blackpaw-studio/leo/internal/harness"
)

var errNotYet = errors.New("pi: not implemented yet")

func (Pi) ParseEvents(io.Reader) (harness.Result, error) { return harness.Result{}, errNotYet }
func (Pi) Driver() harness.SessionDriver                 { return nil }
