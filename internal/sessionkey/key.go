// Package sessionkey encodes opaque chat and user IDs separately. The same
// encoding is used for storage, process reuse, cancellation and eviction.
package sessionkey

import "strings"

var escape = strings.NewReplacer("%", "%25", ":", "%3A")

func Chat(chat string) string       { return escape.Replace(chat) + ":" }
func User(chat, user string) string { return Chat(chat) + escape.Replace(user) + ":" }

func MatchesUser(key, user string) bool {
	if user == "" {
		return false
	}
	// An elevated agent suffix belongs to the engine, not to the user ID.
	key = strings.TrimSuffix(key, ":exec")
	last := strings.LastIndexByte(key, ':')
	if last <= 0 || last == len(key)-1 {
		return false
	}
	head := key[:last]
	sep := strings.LastIndexByte(head, ':')
	return sep > 0 && head[sep+1:] == escape.Replace(user)
}
