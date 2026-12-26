package store

import (
	"path/filepath"
	"testing"
)

func TestUpgradeKeepsGroupAndReplyHistory(t *testing.T) {
	db := filepath.Join(t.TempDir(), "old.db")
	s, e := Open(db)
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	g := &Group{ChatID: "g", Enabled: true, AllowedUsers: []string{"a"}}
	if e = s.UpsertGroup(g); e != nil {
		t.Fatal(e)
	}
	if e = s.SaveRecentReply(&RecentReply{StreamID: "before", ChatID: "g", Answer: "old"}); e != nil {
		t.Fatal(e)
	}
	// Construct the previous layout in this disposable database.
	for _, q := range []string{"DROP TABLE group_options", "DROP TABLE turn_recovery", "DROP TABLE archived_reply_ids"} {
		if _, e = s.db.Exec(q); e != nil {
			t.Fatal(e)
		}
	}
	s.Close()
	s, e = Open(db)
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	g, e = s.GetGroup("g")
	if e != nil || g == nil || !g.Allowlist || len(g.AllowedUsers) != 1 || !g.Enabled {
		t.Fatal(g, e)
	}
	g.AllowedUsers = nil
	if e = s.SaveGroup(g, true); e != nil {
		t.Fatal(e)
	}
	g, e = s.GetGroup("g")
	if e != nil || !g.Allowlist || len(g.AllowedUsers) > 0 {
		t.Fatal("empty allowlist lost")
	}
	if r, e := s.LatestReplyInChat("g"); e != nil || r != nil {
		t.Fatal("old binding leaked", e)
	}
	if r, e := s.GetReplyByStreamID("before"); e != nil || r == nil {
		t.Fatal("lost historical feedback mapping", e)
	}
}
