package setup

import (
	"testing"
)

// TestSkillModeIsComparedOnlyWhereFilesHaveModes checks the rule that decides whether a skill is up to date. A file whose
// content matches is up to date on a system without permission bits, whatever mode Stat reports for it, and on a system
// with them it is up to date only at skillFileMode. The rule takes the system as an argument, so it runs on every OS.
func TestSkillModeIsComparedOnlyWhereFilesHaveModes(t *testing.T) {
	t.Parallel()

	if modesComparable("windows") {
		t.Error("modesComparable(windows) = true, want false: Windows has no permission bits to compare")
	}
	for _, goos := range []string{"linux", "darwin"} {
		if !modesComparable(goos) {
			t.Errorf("modesComparable(%s) = false, want true", goos)
		}
	}

	want := []byte("skill content")
	writable := skillFile{state: skillManaged, data: want, perm: 0o666}
	atSkillMode := skillFile{state: skillManaged, data: want, perm: skillFileMode}
	stale := skillFile{state: skillManaged, data: []byte("older content"), perm: skillFileMode}

	if !skillUpToDate(writable, want, false) {
		t.Error("identical content at 0666 is not up to date on a system without permission bits")
	}
	if skillUpToDate(writable, want, true) {
		t.Error("0666 counts as up to date on a system with permission bits; the mode must be rewritten to 0644")
	}
	if !skillUpToDate(atSkillMode, want, true) {
		t.Error("identical content at skillFileMode is not up to date")
	}
	if skillUpToDate(stale, want, false) {
		t.Error("different content counts as up to date when modes are not compared")
	}
}
