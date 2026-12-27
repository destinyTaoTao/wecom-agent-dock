package store

import (
	"database/sql"
	"errors"
	"time"
)

// A later cancellation replaces a vote. The row ID breaks same-second ties.
const latestVote = `f.id = (
	SELECT f2.id FROM feedback_logs f2
	WHERE f2.stream_id=f.stream_id AND f2.voter=f.voter
	ORDER BY f2.created_at DESC,f2.id DESC LIMIT 1
)`

type ReviewCounts struct {
	Delivered, Failed, Timeout, Unconfirmed, Aborted int
}

func (s *Store) ReviewCounts(chatID string, since time.Time) (ReviewCounts, error) {
	var c ReviewCounts
	err := s.db.QueryRow(`SELECT
		COUNT(*) FILTER (WHERE status='ok'),
		COUNT(*) FILTER (WHERE status IN ('error','partial')),
		COUNT(*) FILTER (WHERE status='timeout'),
		COUNT(*) FILTER (WHERE status='delivery_unknown'),
		COUNT(*) FILTER (WHERE status='aborted')
		FROM audit_logs WHERE chat_id=? AND created_at>=? AND agent NOT LIKE '%:exec'`,
		chatID, since.Unix()).Scan(&c.Delivered, &c.Failed, &c.Timeout, &c.Unconfirmed, &c.Aborted)
	return c, err
}

// ReviewEntry deliberately excludes voter identities, feedback text and errors.
type ReviewEntry struct {
	Code, Question, Answer string
	Likes, Dislikes        int
}

func (s *Store) ReviewEntries(chatID string, since time.Time, code string) ([]ReviewEntry, error) {
	// Only surface delivered, current-context replies. A code is scoped to the
	// chat and still has to match a single candidate at pin time.
	rows, err := s.db.Query(`WITH votes AS (
		SELECT r.stream_id, r.created_at,
			COUNT(*) FILTER (WHERE f.rating=1) AS likes,
			COUNT(*) FILTER (WHERE f.rating=2) AS dislikes
		FROM recent_replies r
		JOIN feedback_logs f ON f.stream_id=r.stream_id AND f.chat_id=r.chat_id
		WHERE r.chat_id=? AND r.created_at>=? AND r.agent NOT LIKE '%:exec'
			AND r.stream_id NOT IN (SELECT stream_id FROM archived_reply_ids)
			AND (?='' OR substr(r.stream_id,1,10)=?)
			AND f.rating IN (1,2) AND `+latestVote+`
		GROUP BY r.stream_id
	), ranked AS (
		SELECT *,ROW_NUMBER() OVER (PARTITION BY dislikes>0 ORDER BY dislikes DESC,likes DESC,created_at DESC,stream_id) AS pos FROM votes
	)
	SELECT substr(r.stream_id,1,10),r.question,r.answer,v.likes,v.dislikes
	FROM ranked v JOIN recent_replies r ON r.stream_id=v.stream_id
	WHERE pos<=3 ORDER BY v.dislikes>0 DESC, pos`, chatID, since.Unix(), code, code)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var entries []ReviewEntry
	for rows.Next() {
		var e ReviewEntry
		if err := rows.Scan(&e.Code, &e.Question, &e.Answer, &e.Likes, &e.Dislikes); err != nil {
			return nil, err
		}
		entries = append(entries, e)
	}
	return entries, rows.Err()
}

func (s *Store) LastPublicStream(chatID, userID string, since time.Time) (string, error) {
	var id string
	err := s.db.QueryRow(`SELECT stream_id FROM recent_replies
		WHERE chat_id=? AND user_id=? AND created_at>=? AND agent NOT LIKE '%:exec'
			AND stream_id NOT IN (SELECT stream_id FROM archived_reply_ids)
		ORDER BY created_at DESC,rowid DESC LIMIT 1`, chatID, userID, since.Unix()).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}
