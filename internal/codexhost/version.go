package codexhost

import (
	"slices"
	"strconv"
	"strings"

	"github.com/blackpaw-studio/leo/internal/harness/codex"
)

// supported reports whether a codex version is at least
// codex.MinAppServerVersion. A pre-release counts as its release.
func supported(version string) bool {
	got, ok := versionNumbers(version)
	if !ok {
		return false
	}
	least, ok := versionNumbers(codex.MinAppServerVersion)
	return ok && slices.Compare(got, least) >= 0
}

// versionNumbers parses "major.minor.patch[-pre]".
func versionNumbers(version string) ([]int, bool) {
	release, _, _ := strings.Cut(version, "-")
	parts := strings.Split(release, ".")
	if len(parts) != 3 {
		return nil, false
	}
	numbers := make([]int, len(parts))
	for i, part := range parts {
		n, err := strconv.Atoi(part)
		if err != nil {
			return nil, false
		}
		numbers[i] = n
	}
	return numbers, true
}
