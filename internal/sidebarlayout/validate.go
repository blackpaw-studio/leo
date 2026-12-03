package sidebarlayout

import (
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

// The limits a layout must stay within (docs/specs/2026-12-01-sidebar-layout.md).
const (
	MaxSections   = 20
	MaxAgents     = 200
	MaxNameLength = 40

	DensityRows  = "rows"
	DensityTiles = "tiles"

	SortManual   = "manual"
	SortName     = "name"
	SortActivity = "activity"
	SortStatus   = "status"
	SortCreated  = "created"
)

func knownSort(sort string) bool {
	switch sort {
	case SortManual, SortName, SortActivity, SortStatus, SortCreated:
		return true
	}
	return false
}

// stylePattern is the shape of a section style token; which tokens mean
// something is the apps' business.
var stylePattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,23}$`)

var uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// ValidationError is a layout the store refuses; its message is for the
// client's user.
type ValidationError struct{ Reason string }

func (e *ValidationError) Error() string { return e.Reason }

func invalidf(format string, args ...any) error {
	return &ValidationError{Reason: fmt.Sprintf(format, args...)}
}

// Validate checks sections against the layout rules: UUID ids, unique
// case-insensitively; names of 1 to MaxNameLength characters once trimmed; a
// known density; a known sort (empty means unset, which Store.Put fills in); an empty style or a lowercase token of at most 24 characters; non-empty, unpadded agent names, each in at most one place; and at
// most MaxSections sections and MaxAgents agents in all. Agent names are not
// checked against existing agents: one can be deleted while a write is in
// flight.
func Validate(sections []Section) error {
	if len(sections) > MaxSections {
		return invalidf("at most %d sections are allowed", MaxSections)
	}
	ids := make(map[string]struct{}, len(sections))
	agents := make(map[string]struct{})
	for i, s := range sections {
		if !uuidPattern.MatchString(s.ID) {
			return invalidf("section %d: id must be a UUID", i)
		}
		key := strings.ToLower(s.ID)
		if _, dup := ids[key]; dup {
			return invalidf("section %d: duplicate id %s", i, s.ID)
		}
		ids[key] = struct{}{}
		if n := utf8.RuneCountInString(strings.TrimSpace(s.Name)); n < 1 || n > MaxNameLength {
			return invalidf("section %d: name must be 1 to %d characters", i, MaxNameLength)
		}
		if s.Density != DensityRows && s.Density != DensityTiles {
			return invalidf("section %d: density must be %q or %q", i, DensityRows, DensityTiles)
		}
		if s.Sort != "" && !knownSort(s.Sort) {
			return invalidf("section %d: unknown sort %q", i, s.Sort)
		}
		if s.Style != "" && !stylePattern.MatchString(s.Style) {
			return invalidf("section %d: style must be empty or match %s", i, stylePattern)
		}
		for _, a := range s.Agents {
			if strings.TrimSpace(a) == "" {
				return invalidf("section %d: agent name must not be empty", i)
			}
			if a != strings.TrimSpace(a) {
				return invalidf("section %d: agent name %q has leading or trailing whitespace", i, a)
			}
			if _, dup := agents[a]; dup {
				return invalidf("agent %q is in more than one place", a)
			}
			agents[a] = struct{}{}
		}
	}
	if len(agents) > MaxAgents {
		return invalidf("at most %d agents are allowed in total", MaxAgents)
	}
	return nil
}
