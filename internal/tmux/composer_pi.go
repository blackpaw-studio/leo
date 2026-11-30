package tmux

import (
	"regexp"
	"strings"
)

// pi draws its editor as bare rows (no prompt glyph) between two full-width
// rules, with a footer under the bottom rule (cwd, then context usage). While
// a turn runs the top rule carries a braille spinner and a label
// ("── ⠇ Working ──"); a draft taller than the editor puts "↑ n more" /
// "↓ n more" in a rule. Selectors such as /tree draw their own rules right
// above the last pair. Fixtures: testdata/pi_*.txt (pi 1.7.0).
var (
	piRulePattern    = regexp.MustCompile(`^─{2,}(?:\s.*\s)?─{3,}$`)
	piPlainRule      = regexp.MustCompile(`^─{8,}$`)
	piSpinnerPattern = regexp.MustCompile(`[\x{2801}-\x{28FF}]`)
)

// piSelectorGap is how close above the editor's top rule another rule must
// sit to mark a selector (the /tree header box ends 4 rows up) rather than
// chat content.
const piSelectorGap = 4

// piComposer finds pi's live editor: the rows between the last two rules,
// with a footer under them and no selector box directly above.
func piComposer(capture string) (rows []string, busy, ok bool) {
	lines := strings.Split(strings.TrimRight(capture, "\n "), "\n")
	bottom, top := -1, -1
	for i := len(lines) - 1; i >= 0; i-- {
		if !piRulePattern.MatchString(strings.TrimSpace(lines[i])) {
			continue
		}
		if bottom < 0 {
			bottom = i
			continue
		}
		top = i
		break
	}
	if top < 0 || bottom == len(lines)-1 {
		return nil, false, false
	}
	for i := top - 1; i >= 0 && i >= top-piSelectorGap; i-- {
		if piPlainRule.MatchString(strings.TrimSpace(lines[i])) {
			return nil, false, false
		}
	}
	return lines[top+1 : bottom], piSpinnerPattern.MatchString(lines[top]), true
}

// piComposerText is the editor's content, rows trimmed and joined.
func piComposerText(rows []string) string {
	parts := make([]string, 0, len(rows))
	for _, r := range rows {
		if s := strings.TrimSpace(r); s != "" {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, "\n")
}

// PiComposerClassifier classifies one passive capture of pi's TUI.
func PiComposerClassifier(capture string) ComposerState {
	rows, busy, ok := piComposer(capture)
	switch {
	case !ok:
		return ComposerUnknown
	case busy:
		return ComposerBusy
	case piComposerText(rows) == "":
		return ComposerEmpty
	default:
		return ComposerDraft
	}
}

// PiProbeClassifier is pi's readiness-probe classifier: only the live editor
// counts. pi takes input mid-turn (it steers the run), so busy does not
// block the probe.
func PiProbeClassifier(pane string) InputState {
	rows, _, ok := piComposer(pane)
	if !ok {
		return InputUnknown
	}
	if piComposerText(rows) == inputProbe {
		return InputHasContent
	}
	return InputEmpty
}

// PiProfile is pi's readiness-probe profile. pi's editor has no prompt
// glyph, so there is no marker.
func PiProfile() Profile {
	return Profile{Classify: PiProbeClassifier}
}
