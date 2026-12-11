package sidebarlayout_test

import (
	"testing"

	"github.com/blackpaw-studio/leo/internal/config"
	"github.com/blackpaw-studio/leo/internal/sidebarlayout"
)

// A rule's section name must fit the layout's own name limit, or placement
// would fail validation after the config accepted the rule.
func TestAppearanceSectionLimitMatchesLayoutNameLimit(t *testing.T) {
	if config.MaxAppearanceSectionLength != sidebarlayout.MaxNameLength {
		t.Fatalf("MaxAppearanceSectionLength = %d, want sidebarlayout.MaxNameLength = %d",
			config.MaxAppearanceSectionLength, sidebarlayout.MaxNameLength)
	}
}
