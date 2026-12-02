package sidebarlayout

// Observer adapts a Store to agent.Manager's name observer: a deleted agent
// leaves its section and a renamed one keeps its place. A failed write is
// reported through Logf (the lifecycle change itself has already happened and
// cannot be undone); a nil Logf drops the report.
type Observer struct {
	Store *Store
	Logf  func(format string, args ...any)
}

// AgentRemoved prunes name from the layout.
func (o Observer) AgentRemoved(name string) {
	if err := o.Store.RemoveAgent(name); err != nil {
		o.logf("sidebar layout: pruning %q: %v", name, err)
	}
}

// AgentRenamed renames the agent inside its section.
func (o Observer) AgentRenamed(oldName, newName string) {
	if err := o.Store.RenameAgent(oldName, newName); err != nil {
		o.logf("sidebar layout: renaming %q to %q: %v", oldName, newName, err)
	}
}

func (o Observer) logf(format string, args ...any) {
	if o.Logf != nil {
		o.Logf(format, args...)
	}
}
