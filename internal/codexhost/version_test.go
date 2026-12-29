package codexhost

import "testing"

func TestHostSupportedVersion(t *testing.T) {
	for version, want := range map[string]bool{
		"0.180.0": true, "0.180.1": true, "0.181.0": true, "1.0.0": true, "0.200.0-alpha.1": true,
		"0.179.9": false, "0.18.0": false, "": false, "unknown": false, "0.180": false,
	} {
		if got := supported(version); got != want {
			t.Errorf("supported(%q) = %v, want %v", version, got, want)
		}
	}
}
