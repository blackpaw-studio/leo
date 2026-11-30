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
)

// agyComposer finds agy's live composer: rows between the last two rules,
// opening with the prompt glyph, with at most one status line under the
// bottom rule. Dialogs (permission, trust, onboarding, sign-in) never match.
func agyComposer(capture string) (rows []string, footer string, ok bool) {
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
		return nil, "", false
	}
	rows = lines[top+1 : bottom]
	if len(rows) == 0 || !strings.HasPrefix(strings.TrimLeft(rows[0], " \t"), agyPromptGlyph) {
		return nil, "", false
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
		return nil, "", false
	}
	if len(rest) == 1 {
		footer = rest[0]
	}
	return rows, footer, true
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
