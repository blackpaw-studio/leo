package sidebarlayout

import (
	"slices"
	"strings"

	"github.com/google/uuid"
)

// PlaceRequest asks for Agent to be filed under the section named Section.
type PlaceRequest struct {
	Agent   string `json:"agent"`
	Section string `json:"section"`
}

// PlacedAgent is one agent PlaceAgents filed, under the section's stored name.
type PlacedAgent struct {
	Agent   string `json:"agent"`
	Section string `json:"section"`
}

// PlaceResult is what PlaceAgents changed. Both slices are non-nil.
type PlaceResult struct {
	Placed          []PlacedAgent `json:"placed"`
	CreatedSections []string      `json:"created_sections"`
}

// PlaceAgents files each requested agent that is in no section yet under the
// section of that name (case-insensitive, trimmed), appending a new rows /
// manual section at the end when none exists, as a single stored change: one
// revision bump and one event for the whole batch. An agent already in any
// section is left alone, including one placed earlier in the same batch.
// Nothing is committed when nothing changes. An invalid result (too many
// sections or agents) is a *ValidationError and stores nothing.
func (s *Store) PlaceAgents(reqs []PlaceRequest) (PlaceResult, error) {
	res := PlaceResult{Placed: []PlacedAgent{}, CreatedSections: []string{}}
	s.mu.Lock()
	defer s.mu.Unlock()
	next := clone(s.layout)
	grouped := make(map[string]struct{})
	for _, sec := range next.Sections {
		for _, a := range sec.Agents {
			grouped[a] = struct{}{}
		}
	}
	for _, req := range reqs {
		name := strings.TrimSpace(req.Section)
		if _, done := grouped[req.Agent]; done || name == "" {
			continue
		}
		i := slices.IndexFunc(next.Sections, func(sec Section) bool {
			return strings.EqualFold(strings.TrimSpace(sec.Name), name)
		})
		if i < 0 {
			next.Sections = append(next.Sections, Section{
				ID: strings.ToUpper(uuid.NewString()), Name: name, Density: DensityRows, Sort: SortManual, Agents: []string{},
			})
			i = len(next.Sections) - 1
			res.CreatedSections = append(res.CreatedSections, name)
		}
		next.Sections[i].Agents = append(next.Sections[i].Agents, req.Agent)
		grouped[req.Agent] = struct{}{}
		res.Placed = append(res.Placed, PlacedAgent{Agent: req.Agent, Section: strings.TrimSpace(next.Sections[i].Name)})
	}
	if len(res.Placed) == 0 {
		return res, nil
	}
	if err := Validate(next.Sections); err != nil {
		return PlaceResult{Placed: []PlacedAgent{}, CreatedSections: []string{}}, err
	}
	if _, err := s.commitLocked(next); err != nil {
		return PlaceResult{Placed: []PlacedAgent{}, CreatedSections: []string{}}, err
	}
	return res, nil
}
