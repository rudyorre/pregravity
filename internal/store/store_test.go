package store

import (
	"strings"
	"testing"
	"time"
)

func TestMemoryProfileSearchAndJournal(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	if err := st.WriteUserProfile("# User Profile\n- Home airport: SFO\n- Prefers window seats on ANA"); err != nil {
		t.Fatalf("write profile: %v", err)
	}
	if err := st.AppendMemory("Looking for Tokyo flights in March under $750"); err != nil {
		t.Fatalf("append memory: %v", err)
	}
	if _, err := st.AppendJournal("Checked SFO to NRT nonstop prices"); err != nil {
		t.Fatalf("append journal: %v", err)
	}

	prof, err := st.ReadUserProfile()
	if err != nil || !strings.Contains(prof, "SFO") {
		t.Fatalf("unexpected profile: %q err=%v", prof, err)
	}

	hits, err := st.SearchMemory("SFO", 10)
	if err != nil || len(hits) < 2 {
		t.Fatalf("expected >=2 hits for SFO, got %+v err=%v", hits, err)
	}
	hits, err = st.SearchMemory("tokyo march", 10)
	if err != nil || len(hits) != 1 || hits[0].Source != "MEMORY.md" {
		t.Fatalf("expected 1 hit in MEMORY.md, got %+v err=%v", hits, err)
	}
}

func TestTriggersOneShotAndRecurringClaim(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	loc := time.FixedZone("PST", -8*3600)

	// Invalid: neither at nor cron.
	if _, err := st.AddTrigger("bad", "ping", "", "", 42, loc); err == nil {
		t.Fatal("expected error when neither at nor cron is set")
	}

	oneShot, err := st.AddTrigger("Call mom", "Remind user to call mom", "2026-12-15 14:00", "", 42, loc)
	if err != nil {
		t.Fatalf("add one-shot: %v", err)
	}
	recurring, err := st.AddTrigger("Flight watch", "Check SFO->NRT fares", "", "0 9 * * *", 42, loc)
	if err != nil {
		t.Fatalf("add recurring: %v", err)
	}

	// 08:59 -> nothing due.
	due, err := st.ClaimDueTriggers(time.Date(2026, 12, 15, 8, 59, 0, 0, loc), loc)
	if err != nil || len(due) != 0 {
		t.Fatalf("expected 0 due at 08:59, got %+v err=%v", due, err)
	}

	// 09:00 -> recurring fires once, not twice in same minute.
	t9 := time.Date(2026, 12, 15, 9, 0, 10, 0, loc)
	due, err = st.ClaimDueTriggers(t9, loc)
	if err != nil || len(due) != 1 || due[0].ID != recurring.ID {
		t.Fatalf("expected recurring trigger at 09:00, got %+v err=%v", due, err)
	}
	due, err = st.ClaimDueTriggers(t9.Add(20*time.Second), loc)
	if err != nil || len(due) != 0 {
		t.Fatalf("expected dedup in same minute, got %+v err=%v", due, err)
	}

	// 14:00 -> one-shot fires once and disables itself.
	t14 := time.Date(2026, 12, 15, 14, 0, 5, 0, loc)
	due, err = st.ClaimDueTriggers(t14, loc)
	if err != nil || len(due) != 1 || due[0].ID != oneShot.ID {
		t.Fatalf("expected one-shot trigger at 14:00, got %+v err=%v", due, err)
	}
	due, err = st.ClaimDueTriggers(t14.Add(time.Minute), loc)
	if err != nil || len(due) != 0 {
		t.Fatalf("expected one-shot disabled after firing, got %+v err=%v", due, err)
	}

	// Delete recurring trigger.
	if err := st.DeleteTrigger(recurring.ID); err != nil {
		t.Fatalf("delete trigger: %v", err)
	}
	rem, _ := st.ListTriggers(false)
	if len(rem) != 0 {
		t.Fatalf("expected 0 enabled triggers left, got %+v", rem)
	}
}

func TestSessionIDAndHandoffsAndPathTraversal(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	if err := st.SaveACPSessionID("../escape", "abc"); err == nil {
		t.Fatal("expected traversal session key to be rejected")
	}
	if err := st.SaveACPSessionID("tg-99", "uuid-1234"); err != nil {
		t.Fatalf("save session id: %v", err)
	}
	if got := st.LoadACPSessionID("tg-99"); got != "uuid-1234" {
		t.Fatalf("got session id %q, want uuid-1234", got)
	}
	if err := st.ClearACPSessionID("tg-99"); err != nil {
		t.Fatalf("clear session id: %v", err)
	}
	if got := st.LoadACPSessionID("tg-99"); got != "" {
		t.Fatalf("expected empty session id after clear, got %q", got)
	}

	h, err := st.CreateHandoff("Refactor auth", "Simplify token flow", "From Telegram", "Keep tests green")
	if err != nil {
		t.Fatalf("create handoff: %v", err)
	}
	if _, err := st.CompleteHandoff(h.ID, "Done cleanly."); err != nil {
		t.Fatalf("complete handoff: %v", err)
	}
	done, err := st.ListHandoffs("done")
	if err != nil || len(done) != 1 || !strings.Contains(done[0].Outcome, "Done cleanly.") {
		t.Fatalf("expected completed handoff, got %+v err=%v", done, err)
	}
}
