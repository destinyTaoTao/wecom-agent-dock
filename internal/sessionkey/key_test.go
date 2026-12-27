package sessionkey

import (
	"strings"
	"testing"
)

func TestOpaqueIDsCannotOverlap(t *testing.T) {
	for _, pair := range [][2]string{{"x:y", "z"}, {"x", "y:z"}, {"x%3Ay", "z"}, {"x", "y%3Az"}} {
		key := User(pair[0], pair[1]) + "claude:exec"
		if !MatchesUser(key, pair[1]) || MatchesUser(key, "claude") || !strings.HasPrefix(key, Chat(pair[0])) {
			t.Fatalf("wrong principal for %q", key)
		}
		if strings.Count(key, ":") != 3 {
			t.Fatal(key)
		}
	}
	if User("x:y", "z") == User("x", "y:z") || User("x:y", "z") == User("x%3Ay", "z") || strings.HasPrefix(User("x:y", "z"), Chat("x")) {
		t.Fatal("ambiguous ID encoding")
	}
}
