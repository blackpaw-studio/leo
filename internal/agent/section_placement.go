package agent

import (
	"github.com/blackpaw-studio/leo/internal/config"
	"github.com/blackpaw-studio/leo/internal/sidebarlayout"
)

// SectionStore is the slice of sidebarlayout.Store the placer needs.
type SectionStore interface {
	PlaceAgents(reqs []sidebarlayout.PlaceRequest) (sidebarlayout.PlaceResult, error)
}

// SectionPlacer files agents into sidebar sections by appearance_rules'
// section field. It is the Manager's CreateObserver, so it runs once per
// agent, at creation: an agent the user later drags elsewhere stays there.
// Placement is best effort and never fails a spawn; errors are reported
// through Logf (nil drops them).
type SectionPlacer struct {
	Store  SectionStore
	Config func() (*config.Config, error)
	Logf   func(format string, args ...any)
}

// AgentCreated places the new agent when a rule gives it a section; with no
// matching rule it does nothing and never touches the store.
func (p SectionPlacer) AgentCreated(rec Record) {
	cfg, err := p.Config()
	if err != nil {
		p.logf("sidebar layout: placing %q: loading config: %v", rec.Name, err)
		return
	}
	section, rule, ok := AgentSection(cfg, rec.Name, rec.Template, rec.Environments)
	if !ok {
		return
	}
	req := sidebarlayout.PlaceRequest{Agent: rec.Name, Section: section}
	if _, err := p.Store.PlaceAgents([]sidebarlayout.PlaceRequest{req}); err != nil {
		p.logf("sidebar layout: placing %q by appearance_rules[%d] (section %q): %v", rec.Name, rule, section, err)
	}
}

// ApplyUngrouped places every given agent a section rule matches, as one
// batch. The store skips any that already sit in a section, so callers may
// pass every agent on the host.
func (p SectionPlacer) ApplyUngrouped(agents []Record) (sidebarlayout.PlaceResult, error) {
	empty := sidebarlayout.PlaceResult{Placed: []sidebarlayout.PlacedAgent{}, CreatedSections: []string{}}
	cfg, err := p.Config()
	if err != nil {
		return empty, err
	}
	var reqs []sidebarlayout.PlaceRequest
	for _, rec := range agents {
		if section, _, ok := AgentSection(cfg, rec.Name, rec.Template, rec.Environments); ok {
			reqs = append(reqs, sidebarlayout.PlaceRequest{Agent: rec.Name, Section: section})
		}
	}
	if len(reqs) == 0 {
		return empty, nil
	}
	return p.Store.PlaceAgents(reqs)
}

func (p SectionPlacer) logf(format string, args ...any) {
	if p.Logf != nil {
		p.Logf(format, args...)
	}
}

// SectionRules applies the section rules to a host's existing agents: the
// service behind POST /sidebar/layout/apply-rules.
type SectionRules struct {
	Placer SectionPlacer
	// Agents lists every agent on the host (the placer's store skips any
	// already in a section).
	Agents func() []Record
}

// ApplySectionRules files every listed agent that a section rule matches and
// that sits in no section yet.
func (r SectionRules) ApplySectionRules() (sidebarlayout.PlaceResult, error) {
	return r.Placer.ApplyUngrouped(r.Agents())
}
