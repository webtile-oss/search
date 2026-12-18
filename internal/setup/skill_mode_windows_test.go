//go:build windows

package setup

import (
	"strings"
	"testing"
)

// TestSetupLeavesAnIdenticalSkillAloneOnWindows runs setup twice with the same options. The second run must report the
// skill as up to date and must not rewrite it, although Windows reports the file with mode 0666 and not 0644.
func TestSetupLeavesAnIdenticalSkillAloneOnWindows(t *testing.T) {
	t.Parallel()
	h := newFakeHost(t, "claude")
	if code, _, stderr := runSetup(t, h, Options{Yes: true, Harness: "claude"}); code != ExitOK {
		t.Fatalf("first setup = %d: %s", code, stderr)
	}
	code, stdout, stderr := runSetup(t, h, Options{Yes: true, Harness: "claude"})
	if code != ExitOK {
		t.Fatalf("second setup = %d: %s", code, stderr)
	}
	if !strings.Contains(stdout, "up to date") {
		t.Fatalf("the second setup does not report the identical skill as up to date:\n%s", stdout)
	}
	if strings.Contains(stdout, "mode 0666 becomes 0644") {
		t.Fatalf("the second setup rewrites the identical skill for its mode:\n%s", stdout)
	}
}
