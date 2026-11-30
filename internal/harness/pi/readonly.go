package pi

// SupportsReadOnlySandbox: a read-only launch declares only pi's read tools
// and leo's MCP tools (--tools), loads no extension but pi's MCP support, and
// carries a leo-only mcp.json. pi has no OS sandbox; bash, edit and write are
// simply never declared, so a call to them fails with "Tool bash not found"
// (verified on 1.7.0).
func (Pi) SupportsReadOnlySandbox() bool { return true }
