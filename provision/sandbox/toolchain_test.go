package sandbox

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

func TestToolchainGoMatchesGoMod(t *testing.T) {
	mod, err := os.ReadFile("../../go.mod")
	if err != nil {
		t.Fatal(err)
	}
	want := regexp.MustCompile(`(?m)^go (\S+)`).FindStringSubmatch(string(mod))
	got := regexp.MustCompile(`(?m)^GO_VERSION=(\S+)`).FindStringSubmatch(Toolchain)
	if want == nil || got == nil || want[1] != got[1] {
		t.Errorf("toolchain.sh installs Go %v, go.mod wants %v", got, want)
	}
}

// A CRLF checkout would embed a script bash can't run.
func TestToolchainHasNoCarriageReturns(t *testing.T) {
	if strings.Contains(Toolchain, "\r") {
		t.Error("toolchain.sh has CRLF line ends")
	}
}
