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
	base, err := os.ReadFile("../agent-base.yaml")
	if err != nil {
		t.Fatal(err)
	}
	want := regexp.MustCompile(`(?m)^go (\S+)`).FindStringSubmatch(string(mod))
	for name, script := range map[string]string{"toolchain.sh": Toolchain, "agent-base.yaml": string(base)} {
		got := regexp.MustCompile(`(?m)^ *GO_VERSION=(\S+)`).FindStringSubmatch(script)
		if want == nil || got == nil || want[1] != got[1] {
			t.Errorf("%s installs Go %v, go.mod wants %v", name, got, want)
		}
	}
}

// A CRLF checkout would embed a script bash can't run.
func TestToolchainHasNoCarriageReturns(t *testing.T) {
	if strings.Contains(Toolchain, "\r") {
		t.Error("toolchain.sh has CRLF line ends")
	}
}
