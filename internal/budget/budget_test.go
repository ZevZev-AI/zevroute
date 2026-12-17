package budget

import (
	"testing"
	"time"
)

func TestReserveCappedAtRatio(t *testing.T) {
	now := time.Unix(0, 0)
	b := New(now, 20*time.Second, time.Time{}, 0, 0.5)
	// A fixed 30s reserve would starve a 20s request; the cap leaves half.
	if got := b.StageDeadline(now, 30*time.Second).Sub(now); got != 10*time.Second {
		t.Fatalf("stage window = %s", got)
	}
	if got := b.StageDeadline(now, 4*time.Second).Sub(now); got != 16*time.Second {
		t.Fatalf("stage window = %s", got)
	}
}

func TestCallerDeadlineOnlyShortens(t *testing.T) {
	now := time.Unix(0, 0)
	if b := New(now, 10*time.Second, now.Add(time.Hour), 0, 0.5); b.Deadline != now.Add(10*time.Second) {
		t.Fatal("caller must not extend the scene budget")
	}
	if b := New(now, 10*time.Second, now.Add(3*time.Second), 300*time.Millisecond, 0.5); b.Deadline != now.Add(2700*time.Millisecond) {
		t.Fatalf("deadline = %s", b.Deadline.Sub(now))
	}
}

func TestAttemptWindow(t *testing.T) {
	now := time.Unix(0, 0)
	if d := AttemptDeadline(now, now.Add(5*time.Second), time.Second); d != now.Add(time.Second) {
		t.Fatal("attempt timeout should cap")
	}
	if d := AttemptDeadline(now, now.Add(5*time.Second), 0); d != now.Add(5*time.Second) {
		t.Fatal("no timeout uses the stage window")
	}
	if CanStart(now, now.Add(400*time.Millisecond), 500*time.Millisecond) {
		t.Fatal("must not start below min_start")
	}
}
