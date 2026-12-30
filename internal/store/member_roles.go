package store

const MemberRolePrefix = "member_role:"

type MemberRole struct {
	UserID string
	Role   string
}

// Only local fallback assignments belong in the inventory. Cleared roles
// retain their key with an empty value and must not be listed.
func (s *Store) ListMemberRoles() ([]MemberRole, error) {
	rows, err := s.reader().Query("SELECT substr(key, ?), value FROM kv_state WHERE key GLOB ? AND value <> '' ORDER BY key", len(MemberRolePrefix)+1, MemberRolePrefix+"*")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var roles []MemberRole
	for rows.Next() {
		var entry MemberRole
		if err := rows.Scan(&entry.UserID, &entry.Role); err != nil {
			return nil, err
		}
		roles = append(roles, entry)
	}
	return roles, rows.Err()
}
