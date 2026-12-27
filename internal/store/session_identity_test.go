package store

import "testing"

func TestOpaqueSessionAndRecoveryIDs(t *testing.T) {
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, p := range [][2]string{{"x:y", "z"}, {"x", "y:z"}, {"x%3Ay", "z"}} {
		if err := s.SaveSession(&Session{ChatID: p[0], UserID: p[1], ThreadID: p[0], Agent: "codex"}); err != nil {
			t.Fatal(err)
		}
		if err := s.SaveRecovery(p[0], p[1], "codex", Recovery{Answer: p[0], Pending: true, Scope: "access"}); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range [][2]string{{"x:y", "z"}, {"x", "y:z"}, {"x%3Ay", "z"}} {
		got, err := s.GetSession(p[0], p[1], "codex")
		if err != nil || got == nil || got.ThreadID != p[0] {
			t.Fatal("thread crossed a boundary")
		}
		answer, err := s.Recovery(p[0], p[1], "codex")
		if err != nil || answer.Answer != p[0] || !answer.Pending || answer.Scope != "access" {
			t.Fatal("recovery crossed a boundary")
		}
	}
	if err := s.SaveSession(&Session{ChatID: "x", UserID: "y", Agent: "codex", SessionKey: "other:y:codex"}); err == nil {
		t.Fatal("accepted inconsistent key")
	}
}
