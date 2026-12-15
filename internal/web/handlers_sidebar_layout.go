package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/blackpaw-studio/leo/internal/sidebarlayout"
)

// Sidebar layout routes (docs/specs/2026-12-01-sidebar-layout.md): the
// machine's named agent sections, one layout per daemon, written with a base
// revision so two apps never overwrite each other blindly.

// Error classes of the sidebar layout routes.
const (
	CodeInvalidLayout = "invalid_layout"
	CodeConflict      = "conflict"
)

// maxSidebarLayoutBody caps PUT /sidebar/layout; 200 agents and 20 sections
// fit in a fraction of it.
const maxSidebarLayoutBody = 64 << 10

// SidebarLayoutService is the store behind the sidebar layout routes;
// *sidebarlayout.Store implements it.
type SidebarLayoutService interface {
	Get() sidebarlayout.Layout
	Put(baseRev int, sections []sidebarlayout.Section, styleGiven []bool) (sidebarlayout.Layout, error)
}

// SectionRulesService applies appearance_rules' section field to the agents on
// this host that sit in no section; agent.SectionRules implements it.
type SectionRulesService interface {
	ApplySectionRules() (sidebarlayout.PlaceResult, error)
}

// WithSectionRules wires the service behind POST /sidebar/layout/apply-rules.
// Without it the route answers 503.
func WithSectionRules(svc SectionRulesService) Option {
	return func(s *Server) { s.sectionRules = svc }
}

// WithSidebarLayout wires the layout store the sidebar routes serve. Without
// it they answer 503.
func WithSidebarLayout(svc SidebarLayoutService) Option {
	return func(s *Server) { s.sidebarLayout = svc }
}

// SidebarLayoutGetHandler serves GET /sidebar/layout for the socket and
// /api/v1 alike. svc returns nil when no store is attached (503).
func SidebarLayoutGetHandler(svc func() SidebarLayoutService) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		s := svc()
		if s == nil {
			writeJSON(w, http.StatusServiceUnavailable, apiResponse{Error: "sidebar layout not available"})
			return
		}
		writeJSON(w, http.StatusOK, apiResponse{OK: true, Data: s.Get()})
	}
}

// SidebarLayoutPutHandler serves PUT /sidebar/layout {base_rev, sections}:
// 200 with the stored layout, 409 with the current one when base_rev is
// stale, 400 invalid_layout for a body the store refuses.
func SidebarLayoutPutHandler(svc func() SidebarLayoutService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s := svc()
		if s == nil {
			writeJSON(w, http.StatusServiceUnavailable, apiResponse{Error: "sidebar layout not available"})
			return
		}
		baseRev, sections, styleGiven, hideGiven, err := decodeSidebarLayoutPut(w, r)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, apiResponse{Error: err.Error(), Code: CodeInvalidLayout})
			return
		}
		// Resolved against the layout read here: if it moves before Put, base_rev
		// no longer matches and Put answers 409 rather than using a stale value.
		fillUnsetHideStopped(sections, hideGiven, s.Get().Sections)
		layout, err := s.Put(baseRev, sections, styleGiven)
		if err != nil {
			writeSidebarLayoutError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, apiResponse{OK: true, Data: layout})
	}
}

// SidebarLayoutApplyRulesHandler serves POST /sidebar/layout/apply-rules: it
// files every ungrouped agent a section rule matches, once, and answers
// {placed:[{agent,section}], created_sections:[name]} (both always arrays).
// Agents already in a section are never moved. 503 without a service, 422
// invalid_layout when the result would break the layout limits.
func SidebarLayoutApplyRulesHandler(svc func() SectionRulesService) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		s := svc()
		if s == nil {
			writeJSON(w, http.StatusServiceUnavailable, apiResponse{Error: "section rules not available"})
			return
		}
		res, err := s.ApplySectionRules()
		var invalid *sidebarlayout.ValidationError
		switch {
		case errors.As(err, &invalid):
			writeJSON(w, http.StatusUnprocessableEntity, apiResponse{Error: invalid.Reason, Code: CodeInvalidLayout})
			return
		case err != nil:
			writeJSON(w, http.StatusInternalServerError, apiResponse{Error: err.Error()})
			return
		}
		if res.Placed == nil {
			res.Placed = []sidebarlayout.PlacedAgent{}
		}
		if res.CreatedSections == nil {
			res.CreatedSections = []string{}
		}
		writeJSON(w, http.StatusOK, apiResponse{OK: true, Data: res})
	}
}

func writeSidebarLayoutError(w http.ResponseWriter, err error) {
	var conflict *sidebarlayout.ConflictError
	var invalid *sidebarlayout.ValidationError
	switch {
	case errors.As(err, &conflict):
		writeConfigError(w, &ConfigError{Status: http.StatusConflict, Code: CodeConflict, Message: conflict.Error(), Data: conflict.Current})
	case errors.As(err, &invalid):
		writeJSON(w, http.StatusBadRequest, apiResponse{Error: invalid.Reason, Code: CodeInvalidLayout})
	default:
		writeJSON(w, http.StatusInternalServerError, apiResponse{Error: err.Error()})
	}
}

// decodeSidebarLayoutPut reads {base_rev, sections}, refusing unknown fields,
// a body over maxSidebarLayoutBody, and a missing base_rev or sections (so a
// malformed client can never wipe the layout by omission).
func decodeSidebarLayoutPut(w http.ResponseWriter, r *http.Request) (int, []sidebarlayout.Section, []bool, []bool, error) {
	var body struct {
		BaseRev  *int                 `json:"base_rev"`
		Sections *[]sidebarLayoutWire `json:"sections"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxSidebarLayoutBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return 0, nil, nil, nil, fmt.Errorf("body exceeds %d bytes", maxSidebarLayoutBody)
		}
		return 0, nil, nil, nil, fmt.Errorf("malformed JSON body: %v", err)
	}
	if body.BaseRev == nil || *body.BaseRev < 0 {
		return 0, nil, nil, nil, errors.New("base_rev must be a non-negative integer")
	}
	if body.Sections == nil {
		return 0, nil, nil, nil, errors.New("sections must be an array")
	}
	sections := make([]sidebarlayout.Section, len(*body.Sections))
	styleGiven := make([]bool, len(sections))
	hideGiven := make([]bool, len(sections))
	for i, ws := range *body.Sections {
		if ws.Sort != nil && *ws.Sort == "" {
			return 0, nil, nil, nil, fmt.Errorf("section %d: sort must not be empty", i)
		}
		sections[i] = sidebarlayout.Section{ID: ws.ID, Name: ws.Name, Density: ws.Density, Agents: ws.Agents}
		if ws.HideStopped != nil {
			sections[i].HideStopped, hideGiven[i] = *ws.HideStopped, true
		}
		if ws.Sort != nil {
			sections[i].Sort = *ws.Sort
		}
		if ws.Style != nil {
			sections[i].Style, styleGiven[i] = *ws.Style, true
		}
	}
	return *body.BaseRev, sections, styleGiven, hideGiven, nil
}

// sidebarLayoutWire is a section as a client sends it. Sort is a pointer so
// an omitted sort reaches the store as unset (keep the stored value) rather
// than as a value. Style is a pointer too, but an explicit "" is meaningful
// there: it clears the style.
type sidebarLayoutWire struct {
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	Density string   `json:"density"`
	Agents  []string `json:"agents"`
	Sort    *string  `json:"sort"`
	Style   *string  `json:"style"`

	HideStopped *bool `json:"hide_stopped"`
}

// fillUnsetHideStopped gives each section that did not send hide_stopped the
// stored value of the section with the same id (case-insensitive); a new id
// gets false. An explicit false is kept as sent.
func fillUnsetHideStopped(sections []sidebarlayout.Section, given []bool, stored []sidebarlayout.Section) {
	byID := make(map[string]bool, len(stored))
	for _, st := range stored {
		byID[strings.ToLower(st.ID)] = st.HideStopped
	}
	for i := range sections {
		if !given[i] {
			sections[i].HideStopped = byID[strings.ToLower(sections[i].ID)]
		}
	}
}

// sidebarLayoutService is the attached store, nil when none is.
func (s *Server) sidebarLayoutService() SidebarLayoutService { return s.sidebarLayout }

// sectionRulesService is the attached section-rules service, nil when none is.
func (s *Server) sectionRulesService() SectionRulesService { return s.sectionRules }
