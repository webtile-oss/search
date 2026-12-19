package mcpserver

import (
	"testing"
	"time"
)

// textNotice is a notice provider that always returns text, like a Notifier while a newer release is known.
type textNotice struct{ text string }

func (n textNotice) PendingNotice() string { return n.text }

// instructedNotice is a notice provider that also knows of a newer release at start.
type instructedNotice struct{ textNotice }

func (instructedNotice) UpdateInstructions() string { return "An update is available." }

// TestSessionNoticeComesBackAfterTheRepeatInterval checks that the notice is given with the first successful result, not
// again before every has passed since it was last given, and again once it has.
func TestSessionNoticeComesBackAfterTheRepeatInterval(t *testing.T) {
	t.Parallel()

	const text = "An update to webtile-search is available with bug fixes and new features."
	clock := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	n := &sessionNotice{provider: textNotice{text}, every: time.Hour, now: func() time.Time { return clock }}
	steps := []struct {
		advance time.Duration
		want    string
	}{
		{0, text},
		{time.Minute, ""},
		{58 * time.Minute, ""},
		{time.Minute, text},
		{30 * time.Minute, ""},
		{2 * time.Hour, text},
	}
	for i, step := range steps {
		clock = clock.Add(step.advance)
		if got := n.take(); got != step.want {
			t.Fatalf("step %d (+%v): take() = %q, want %q", i, step.advance, got, step.want)
		}
	}
}

// TestServerInstructionsCarryTheUpdateInstruction checks that a provider that knows of a newer release at start adds its
// instruction after the default instructions, and that other providers leave them unchanged.
func TestServerInstructionsCarryTheUpdateInstruction(t *testing.T) {
	t.Parallel()

	if got := serverInstructions(nil); got != DefaultInstructions {
		t.Fatalf("serverInstructions(nil) = %q, want the default", got)
	}
	if got := serverInstructions(textNotice{"x"}); got != DefaultInstructions {
		t.Fatalf("serverInstructions(plain provider) = %q, want the default", got)
	}
	if got, want := serverInstructions(instructedNotice{textNotice{"x"}}), DefaultInstructions+"\nAn update is available."; got != want {
		t.Fatalf("serverInstructions(instructed provider) = %q, want %q", got, want)
	}
}
