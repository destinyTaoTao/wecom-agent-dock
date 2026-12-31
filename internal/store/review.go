package store

import (
	"database/sql"
	"errors"
	"strings"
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
	err := s.reader().QueryRow(`SELECT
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

func cleanReviewCodes(codes []string) []string {
	if len(codes) == 0 {
		return nil
	}
	out := make([]string, 0, len(codes))
	for _, c := range codes {
		if trimmed := strings.TrimSpace(c); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func (s *Store) ReviewEntries(chatID string, since time.Time, code string, excludeCodes ...string) ([]ReviewEntry, error) {
	// Only surface delivered, current-context replies. A code is scoped to the
	// chat and still has to match a single candidate at pin time.
	var excluded []string
	if code == "" {
		excluded = cleanReviewCodes(excludeCodes)
	}
	args := make([]any, 0, 4+len(excluded))
	args = append(args, chatID, since.Unix(), code, code)
	filterClause := ""
	if len(excluded) > 0 {
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(excluded)), ",")
		filterClause = " WHERE dislikes > 0 OR substr(stream_id,1,10) NOT IN (" + placeholders + ")"
		for _, c := range excluded {
			args = append(args, c)
		}
	}
	rows, err := s.reader().Query(`WITH votes AS (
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
	), filtered AS (
		SELECT * FROM votes`+filterClause+`
	), ranked AS (
		SELECT *,ROW_NUMBER() OVER (PARTITION BY dislikes>0 ORDER BY dislikes DESC,likes DESC,created_at DESC,stream_id) AS pos FROM filtered
	)
	SELECT substr(r.stream_id,1,10),r.question,r.answer,v.likes,v.dislikes
	FROM ranked v JOIN recent_replies r ON r.stream_id=v.stream_id
	WHERE pos<=3 ORDER BY v.dislikes>0 DESC, pos`, args...)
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

// PendingPositiveReviewCount returns the number of unarchived, unpinned public
// replies in chatID since cutoff that have positive feedback and no negative feedback.
func (s *Store) PendingPositiveReviewCount(chatID string, since time.Time, excludeCodes ...string) (int, error) {
	excluded := cleanReviewCodes(excludeCodes)
	args := make([]any, 0, 2+len(excluded))
	args = append(args, chatID, since.Unix())
	excludeClause := ""
	if len(excluded) > 0 {
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(excluded)), ",")
		excludeClause = "\n\t\t\tAND substr(r.stream_id,1,10) NOT IN (" + placeholders + ")"
		for _, c := range excluded {
			args = append(args, c)
		}
	}
	var n int
	err := s.reader().QueryRow(`WITH votes AS (
		SELECT r.stream_id,
			COUNT(*) FILTER (WHERE f.rating=1) AS likes,
			COUNT(*) FILTER (WHERE f.rating=2) AS dislikes
		FROM recent_replies r
		JOIN feedback_logs f ON f.stream_id=r.stream_id AND f.chat_id=r.chat_id
		WHERE r.chat_id=? AND r.created_at>=? AND r.agent NOT LIKE '%:exec'
			AND r.stream_id NOT IN (SELECT stream_id FROM archived_reply_ids)`+excludeClause+`
			AND f.rating IN (1,2) AND `+latestVote+`
		GROUP BY r.stream_id
	)
	SELECT COUNT(*) FROM votes WHERE likes > 0 AND dislikes = 0`, args...).Scan(&n)
	return n, err
}

func (s *Store) LastPublicStream(chatID, userID string, since time.Time) (string, error) {
	var id string
	err := s.reader().QueryRow(`SELECT CASE WHEN agent LIKE '%:exec' OR EXISTS (
			SELECT 1 FROM kv_state WHERE key='replay:blocked:' || stream_id
		) THEN '' ELSE stream_id END FROM recent_replies
		WHERE chat_id=? AND user_id=? AND created_at>=?
			AND stream_id NOT IN (SELECT stream_id FROM archived_reply_ids)
		ORDER BY created_at DESC,rowid DESC LIMIT 1`, chatID, userID, since.Unix()).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

const blockPreviousFeedbackSQL = `INSERT OR REPLACE INTO kv_state(key,value,updated_at)
	SELECT 'replay:blocked:' || stream_id,'',? FROM recent_replies
	WHERE chat_id=? AND user_id=? AND agent NOT LIKE '%:exec'
		AND stream_id NOT IN (SELECT stream_id FROM archived_reply_ids)
	ORDER BY created_at DESC,rowid DESC LIMIT 1`

// BlockPreviousFeedback prevents a text vote after an elevated delivery from
// targeting an earlier public answer. No elevated content or ID is persisted.
func (s *Store) BlockPreviousFeedback(chatID, userID string) error {
	_, err := s.db.Exec(blockPreviousFeedbackSQL, time.Now().Unix(), chatID, userID)
	return err
}

// ConfirmRecoveredReply makes an acknowledged group replay the latest answer
// without creating another vote target or reviving a disputed answer.
func (s *Store) ConfirmRecoveredReply(cached Recovery, r RecentReply) error {
	if r.StreamID == "" || r.Agent == "" || strings.HasSuffix(r.Agent, ":exec") || cached.Scope == "" {
		return errors.New("invalid recovered reply")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := time.Now().Unix()
	oldScope := cached.storedScope()
	if cached.Reply == nil {
		// Legacy caches have no origin ID. Never guess which question was
		// delivered or let a text vote fall through to the preceding answer.
		_, err = tx.Exec(blockPreviousFeedbackSQL, now, r.ChatID, r.UserID)
	} else {
		var eligible bool
		err = tx.QueryRow(`SELECT chat_id=? AND user_id=? AND agent=?
			AND stream_id NOT IN (SELECT stream_id FROM archived_reply_ids)
			FROM recent_replies WHERE stream_id=?`, r.ChatID, r.UserID, r.Agent, cached.Reply.StreamID).Scan(&eligible)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			// The first delivery was unconfirmed. Only this stream is public.
			meta := *cached.Reply
			meta.StreamID = r.StreamID
			cached.Reply = &meta
		case err != nil:
			return err
		case !eligible:
			return errors.New("recovered reply no longer eligible")
		default:
			if _, err := tx.Exec("INSERT INTO kv_state(key,value,updated_at) VALUES(?,?,?)",
				"replay:"+r.StreamID, cached.Reply.StreamID, now); err != nil {
				return err
			}
			r.StreamID = cached.Reply.StreamID
			if _, err := tx.Exec("DELETE FROM kv_state WHERE key=?", "replay:blocked:"+r.StreamID); err != nil {
				return err
			}
		}
		_, err = tx.Exec(saveReplySQL, r.StreamID, r.ChatID, r.UserID, r.Agent, r.Model, r.Role, r.Question, r.Answer, now)
	}
	if err != nil {
		return err
	}
	// Do not extend the recovery TTL or confirm a different answer after reset.
	update, err := tx.Exec(`UPDATE turn_recovery SET pending=0,scope_hash=?
		WHERE session_key=? AND chat_id=? AND user_id=? AND scope_hash=? AND answer=?`,
		cached.storedScope(), SessionKey(r.ChatID, r.UserID, r.Agent), r.ChatID, r.UserID, oldScope, cached.Answer)
	if err != nil {
		return err
	}
	if n, err := update.RowsAffected(); err != nil || n != 1 {
		return errors.New("recovered answer changed")
	}
	return tx.Commit()
}
