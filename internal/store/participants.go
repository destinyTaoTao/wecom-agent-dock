package store

// HasChatSender checks only the sender field of retained callbacks. This
// confirms an exact ID was seen here, not that it still belongs to the group.
func (s *Store) HasChatSender(chatID, userID string) (bool, error) {
	var seen bool
	err := s.reader().QueryRow(`SELECT EXISTS(SELECT 1 FROM audit_logs WHERE chat_id=? AND user_id=?)`, chatID, userID).Scan(&seen)
	return seen, err
}
