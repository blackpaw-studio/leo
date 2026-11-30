package pi

// TurnHooks backs interactive dispatch. Every interactive pi launch already
// loads leo's extension (Args), which reports turn boundaries straight to the
// daemon whenever LEO_DISPATCH_ID is set, so no further args are needed and
// reportCmd goes unused.
func (Pi) TurnHooks([]string) ([]string, error) { return nil, nil }
