package updatecheck

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLegacyInstallerOffIsIgnoredOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "update-check.json")
	if err := os.WriteFile(path, []byte(`{"mode":"off","last_checked":"2026-12-01T00:00:00Z"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if mode, src, err := ResolveMode("", path); err != nil || mode != ModeOn || src != SourceDefault {
		t.Fatalf("legacy off = %q %q %v, want on from the default", mode, src, err)
	}
	if err := SetMode(path, ModeOff); err != nil {
		t.Fatal(err)
	}
	if mode, src, err := ResolveMode("", path); err != nil || mode != ModeOff || src != SourceFile {
		t.Fatalf("user off after 0.1.5 = %q %q %v, want off from the file", mode, src, err)
	}
	st, _, err := ReadState(path)
	if err != nil || st.LastChecked.IsZero() {
		t.Fatalf("SetMode lost last_checked: %+v %v", st, err)
	}
}
