package tmux

import (
	"regexp"
	"strings"
)

// agy (Antigravity CLI) draws its composer as a `>` row between two
// full-width rules, with a one-line footer under the bottom rule: "? for
// shortcuts" when idle, "esc to cancel" while a turn runs, "press ctrl+c
// again to exit" after one Ctrl-C, or the model badge while a draft is typed.
// Fixtures: testdata/antigravity_*.txt
// (agy 1.5.20).
var agyRulePattern = regexp.MustCompile(`^─{8,}$`)

const (
	agyPromptGlyph = ">"
	agyBusyFooter  = "esc to cancel"
	agyIdleFooter  = "? for shortcuts"
)

// agyModeHint is the placeholder signed-in agy shows on an untouched
// composer row, naming the agent mode ("Auto mode: edits & safe commands
// auto-approved (shift+tab to cycle)"; plan and accept-edits word it
// differently, default mode shows none). A pane narrower than the hint gets
// it cut short with "..." (seen at every width from 66 down to 20 columns),
// so the hint ends in either. Fixtures: testdata/antigravity_live_*.txt.
var agyModeHint = regexp.MustCompile(`^[A-Z][A-Za-z-]* mode: .*(\(shift\+tab to cycle\)|\.\.\.)$`)

// agyComposer finds agy's live composer: rows between the last two rules,
// opening with the prompt glyph, with at most one status line under the
// bottom rule. Dialogs (permission, trust, onboarding, sign-in) never match.
func agyComposer(capture string) (rows []string, footer string, ok bool) {
	rows, footer, _, ok = agyComposerAt(capture)
	return rows, footer, ok
}

// agyComposerAt is agyComposer plus the non-blank lines above the
// composer's top rule.
func agyComposerAt(capture string) (rows []string, footer string, above []string, ok bool) {
	lines := strings.Split(strings.TrimRight(capture, "\n "), "\n")
	bottom, top := -1, -1
	for i := len(lines) - 1; i >= 0; i-- {
		if !agyRulePattern.MatchString(strings.TrimSpace(lines[i])) {
			continue
		}
		if bottom < 0 {
			bottom = i
			continue
		}
		top = i
		break
	}
	if top < 0 {
		return nil, "", nil, false
	}
	for _, l := range lines[:top] {
		if strings.TrimSpace(l) != "" {
			above = append(above, strings.TrimSpace(l))
		}
	}
	rows = lines[top+1 : bottom]
	if len(rows) == 0 || !strings.HasPrefix(strings.TrimLeft(rows[0], " \t"), agyPromptGlyph) {
		return nil, "", nil, false
	}
	var rest []string
	for _, l := range lines[bottom+1:] {
		if strings.TrimSpace(l) != "" {
			rest = append(rest, strings.TrimSpace(l))
		}
	}
	// One status line at most: the footer, or the right-aligned model badge
	// agy shows instead of it while the composer holds a draft. Dialogs put
	// their own body under the last rule and fail here.
	if len(rest) > 1 {
		return nil, "", nil, false
	}
	if len(rest) == 1 {
		footer = rest[0]
	}
	if isAgyModeHint(rows, footer) {
		rows = []string{agyPromptGlyph}
	}
	return rows, footer, above, true
}

// isAgyModeHint reports whether the composer holds only agy's mode hint,
// on one row or wrapped over several, under the idle footer. agy drops that
// footer while the composer holds a draft, so typed text that reads like the
// hint stays a draft.
func isAgyModeHint(rows []string, footer string) bool {
	if !strings.HasPrefix(footer, agyIdleFooter) {
		return false
	}
	return agyModeHint.MatchString(strings.Join(strings.Fields(agyComposerText(rows)), " "))
}

// agyInterruptedMarker opens the line agy prints where an Escape cut a turn
// short ("⎿  Interrupted · What should Antigravity CLI do instead?").
const agyInterruptedMarker = "⎿  Interrupted"

// AntigravityTurnInterrupted reports whether agy's screen shows a turn cut
// short by Escape: the live composer is not busy and the last line above it
// is agy's interrupted marker. agy fires no Stop hook for an Escape
// (agy 1.5.20), so this screen is the only sign the turn ended.
func AntigravityTurnInterrupted(capture string) bool {
	_, footer, above, ok := agyComposerAt(capture)
	if !ok || strings.HasPrefix(footer, agyBusyFooter) || len(above) == 0 {
		return false
	}
	return strings.HasPrefix(above[len(above)-1], agyInterruptedMarker)
}

// agyComposerText is the composer's content with the glyph removed and rows
// joined, trimmed.
func agyComposerText(rows []string) string {
	first := strings.TrimPrefix(strings.TrimLeft(rows[0], " \t"), agyPromptGlyph)
	parts := []string{strings.TrimSpace(first)}
	for _, r := range rows[1:] {
		if s := strings.TrimSpace(r); s != "" {
			parts = append(parts, s)
		}
	}
	return strings.TrimSpace(strings.Join(parts, "\n"))
}

// agyScopeRows is the composer rows with agy's prompt glyph removed, for
// paste confirmation (composerScopeText).
func agyScopeRows(rows []string) []string {
	out := append([]string(nil), rows...)
	out[0] = strings.TrimPrefix(strings.TrimLeft(out[0], " \t"), agyPromptGlyph)
	return out
}

// AntigravityComposerClassifier classifies one passive capture of agy's TUI.
func AntigravityComposerClassifier(capture string) ComposerState {
	rows, footer, ok := agyComposer(capture)
	if !ok {
		return ComposerUnknown
	}
	if strings.HasPrefix(footer, agyBusyFooter) {
		return ComposerBusy
	}
	if agyComposerText(rows) == "" {
		return ComposerEmpty
	}
	return ComposerDraft
}

// AntigravityProbeClassifier is agy's readiness-probe classifier: only the
// live composer counts, so a probe char typed into a dialog menu, or a
// history line that happens to equal it, never reads as landed.
func AntigravityProbeClassifier(pane string) InputState {
	rows, _, ok := agyComposer(pane)
	if !ok {
		return InputUnknown
	}
	if agyComposerText(rows) == inputProbe {
		return InputHasContent
	}
	return InputEmpty
}

// AntigravityProfile is agy's readiness-probe profile.
func AntigravityProfile() Profile {
	return Profile{Marker: agyPromptGlyph + " ", Classify: AntigravityProbeClassifier}
}
