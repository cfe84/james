package store

import (
	"database/sql"
	"errors"
	"fmt"

	"james/moneypenny/pkg/envelope"
)

const (
	MaxQueuedEditBytes = 16 << 10
	operatorQueueScope = `session_id = ? AND source = '' AND source_session_id = '' AND reply_channel_id = 0 AND schedule_id = 0`
)

var ErrQueuedPromptUnavailable = errors.New("message is no longer waiting in this session's queue")

func (s *Store) ListOperatorQueuedPrompts(sessionID string) (*envelope.QueuedMessages, error) {
	const limit = 32
	rows, err := s.db.Query(`SELECT id, CASE WHEN length(CAST(prompt AS BLOB)) > ? THEN substr(prompt, 1, 1024) ELSE prompt END,
		length(CAST(prompt AS BLOB)) > ? FROM prompt_queue WHERE `+operatorQueueScope+` ORDER BY created_at, id LIMIT ?`,
		MaxQueuedEditBytes, MaxQueuedEditBytes, sessionID, limit+1)
	if err != nil {
		return nil, fmt.Errorf("list queued messages: %w", err)
	}
	defer rows.Close()
	result := &envelope.QueuedMessages{Items: []envelope.QueuedMessage{}}
	for rows.Next() {
		if len(result.Items) == limit {
			result.More = true
			break
		}
		var item envelope.QueuedMessage
		if err := rows.Scan(&item.ID, &item.Prompt, &item.Truncated); err != nil {
			return nil, fmt.Errorf("read queued message: %w", err)
		}
		result.Items = append(result.Items, item)
	}
	return result, rows.Err()
}

func (s *Store) EditQueuedPrompt(sessionID string, id int64, prompt string) error {
	res, err := s.db.Exec(`UPDATE prompt_queue SET prompt = ? WHERE `+operatorQueueScope+` AND id = ? AND length(CAST(prompt AS BLOB)) <= ?`,
		prompt, sessionID, id, MaxQueuedEditBytes)
	if err != nil {
		return fmt.Errorf("edit queued message: %w", err)
	}
	count, err := res.RowsAffected()
	if err == nil && count == 0 {
		return ErrQueuedPromptUnavailable
	}
	return err
}

func (s *Store) CancelQueuedPrompt(sessionID string, id int64) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var operationID string
	if err := tx.QueryRow(`DELETE FROM prompt_queue WHERE `+operatorQueueScope+` AND id = ? RETURNING operation_id`,
		sessionID, id).Scan(&operationID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrQueuedPromptUnavailable
		}
		return fmt.Errorf("cancel queued message: %w", err)
	}
	if operationID != "" {
		if _, err := tx.Exec(`UPDATE client_operations SET status = ?,
			response_json = json_object('session_id', session_id, 'operation_id', operation_id, 'status', ?, 'queued', json('false'), 'accepted', json('false')),
			updated_at = CURRENT_TIMESTAMP WHERE session_id = ? AND operation_id = ?`,
			OperationCanceled, OperationCanceled, sessionID, operationID); err != nil {
			return fmt.Errorf("record queued message cancellation: %w", err)
		}
	}
	return tx.Commit()
}
