package database

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jellyfin-share/jellyfin-share-backend/internal/models"
)

// StartPlay counts a play and creates its session in one transaction. It returns false
// if the share is expired, revoked or at one of its limits.
func (db *DB) StartPlay(ctx context.Context, session *models.ShareSession) (bool, error) {
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("failed to begin playback: %w", err)
	}
	defer tx.Rollback()

	result, err := tx.ExecContext(ctx, `
		UPDATE shares
		SET total_plays = total_plays + 1,
		    current_concurrent_viewers = current_concurrent_viewers + 1,
		    last_activity_at = NOW()
		WHERE id = $1
		  AND revoked_at IS NULL
		  AND (expires_at IS NULL OR expires_at > NOW())
		  AND (max_total_plays IS NULL OR total_plays < max_total_plays)
		  AND (max_concurrent_viewers IS NULL OR current_concurrent_viewers < max_concurrent_viewers)`,
		session.ShareID)
	if err != nil {
		return false, fmt.Errorf("failed to count play: %w", err)
	}
	if rows, err := result.RowsAffected(); err != nil || rows == 0 {
		return false, err
	}

	_, err = tx.ExecContext(ctx, `
		INSERT INTO share_sessions (
			id, share_id, session_token, client_ip_hash, user_agent, started_at, last_heartbeat_at,
			jellyfin_item_id, audio_stream_index, subtitle_stream_index, video_codec
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
		session.ID, session.ShareID, session.SessionToken,
		session.ClientIPHash, session.UserAgent,
		session.StartedAt, session.LastHeartbeatAt,
		session.JellyfinItemID, session.AudioStreamIndex, session.SubtitleStreamIndex, session.VideoCodec,
	)
	if err != nil {
		return false, fmt.Errorf("failed to create session: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("failed to commit playback: %w", err)
	}
	return true, nil
}

func (db *DB) GetSessionByToken(ctx context.Context, token string) (*models.ShareSession, error) {
	var session models.ShareSession
	query := `SELECT * FROM share_sessions WHERE session_token = $1`

	err := db.GetContext(ctx, &session, query, token)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get session: %w", err)
	}
	return &session, nil
}

func (db *DB) GetSessionByID(ctx context.Context, id uuid.UUID) (*models.ShareSession, error) {
	var session models.ShareSession
	query := `SELECT * FROM share_sessions WHERE id = $1`

	err := db.GetContext(ctx, &session, query, id)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get session: %w", err)
	}
	return &session, nil
}

func (db *DB) GetSessionsByShare(ctx context.Context, shareID uuid.UUID) ([]models.ShareSession, error) {
	var sessions []models.ShareSession
	query := `SELECT * FROM share_sessions WHERE share_id = $1 ORDER BY started_at DESC`

	err := db.SelectContext(ctx, &sessions, query, shareID)
	if err != nil {
		return nil, fmt.Errorf("failed to get sessions: %w", err)
	}
	return sessions, nil
}

func (db *DB) GetActiveSessionsByShare(ctx context.Context, shareID uuid.UUID, heartbeatTimeout time.Duration) ([]models.ShareSession, error) {
	var sessions []models.ShareSession
	cutoff := time.Now().Add(-heartbeatTimeout)
	query := `
		SELECT * FROM share_sessions
		WHERE share_id = $1
		  AND finished_at IS NULL
		  AND last_heartbeat_at > $2
		ORDER BY started_at DESC`

	err := db.SelectContext(ctx, &sessions, query, shareID, cutoff)
	if err != nil {
		return nil, fmt.Errorf("failed to get active sessions: %w", err)
	}
	return sessions, nil
}

func (db *DB) UpdateSessionHeartbeat(ctx context.Context, sessionID uuid.UUID, positionSecs *int64) error {
	var query string
	var args []interface{}

	if positionSecs != nil {
		query = `UPDATE share_sessions SET last_heartbeat_at = NOW(), last_position_secs = $2 WHERE id = $1`
		args = []interface{}{sessionID, *positionSecs}
	} else {
		query = `UPDATE share_sessions SET last_heartbeat_at = NOW() WHERE id = $1`
		args = []interface{}{sessionID}
	}

	_, err := db.ExecContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("failed to update heartbeat: %w", err)
	}
	return nil
}

// FinishSession ends a session and releases its viewer slot, once.
func (db *DB) FinishSession(ctx context.Context, sessionID uuid.UUID, reason models.TerminationReason) error {
	query := `
		WITH finished AS (
			UPDATE share_sessions
			SET finished_at = NOW(), terminated_reason = $2
			WHERE id = $1 AND finished_at IS NULL
			RETURNING share_id
		)
		UPDATE shares
		SET current_concurrent_viewers = GREATEST(current_concurrent_viewers - 1, 0)
		WHERE id = (SELECT share_id FROM finished)`

	_, err := db.ExecContext(ctx, query, sessionID, string(reason))
	if err != nil {
		return fmt.Errorf("failed to finish session: %w", err)
	}
	return nil
}

func (db *DB) TerminateStaleSessionsForShare(ctx context.Context, shareID uuid.UUID, heartbeatTimeout time.Duration) (int64, error) {
	cutoff := time.Now().Add(-heartbeatTimeout)
	query := `
		UPDATE share_sessions
		SET finished_at = NOW(), terminated_reason = $3
		WHERE share_id = $1
		  AND finished_at IS NULL
		  AND last_heartbeat_at < $2`

	result, err := db.ExecContext(ctx, query, shareID, cutoff, string(models.TerminationReasonTimeout))
	if err != nil {
		return 0, fmt.Errorf("failed to terminate stale sessions: %w", err)
	}
	return result.RowsAffected()
}

func (db *DB) TerminateAllSessionsForShare(ctx context.Context, shareID uuid.UUID, reason models.TerminationReason) (int64, error) {
	query := `
		UPDATE share_sessions
		SET finished_at = NOW(), terminated_reason = $2
		WHERE share_id = $1 AND finished_at IS NULL`

	result, err := db.ExecContext(ctx, query, shareID, string(reason))
	if err != nil {
		return 0, fmt.Errorf("failed to terminate sessions: %w", err)
	}
	return result.RowsAffected()
}

func (db *DB) CountActiveSessionsForShare(ctx context.Context, shareID uuid.UUID, heartbeatTimeout time.Duration) (int, error) {
	var count int
	cutoff := time.Now().Add(-heartbeatTimeout)
	query := `
		SELECT COUNT(*) FROM share_sessions
		WHERE share_id = $1
		  AND finished_at IS NULL
		  AND last_heartbeat_at > $2`

	err := db.GetContext(ctx, &count, query, shareID, cutoff)
	if err != nil {
		return 0, fmt.Errorf("failed to count active sessions: %w", err)
	}
	return count, nil
}

func (db *DB) CleanupOldSessions(ctx context.Context, olderThan time.Duration) (int64, error) {
	cutoff := time.Now().Add(-olderThan)
	query := `DELETE FROM share_sessions WHERE finished_at < $1`

	result, err := db.ExecContext(ctx, query, cutoff)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

func (db *DB) ReconcileConcurrentViewers(ctx context.Context, shareID uuid.UUID, heartbeatTimeout time.Duration) error {
	// Lock the share first: a concurrent StartPlay must be visible to the count below.
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to begin reconciliation: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `SELECT 1 FROM shares WHERE id = $1 FOR UPDATE`, shareID); err != nil {
		return fmt.Errorf("failed to lock share: %w", err)
	}

	// Count actual active sessions and update the share's concurrent viewer count
	cutoff := time.Now().Add(-heartbeatTimeout)
	query := `
		UPDATE shares
		SET current_concurrent_viewers = (
			SELECT COUNT(*) FROM share_sessions
			WHERE share_id = $1
			  AND finished_at IS NULL
			  AND last_heartbeat_at > $2
		)
		WHERE id = $1`

	if _, err := tx.ExecContext(ctx, query, shareID, cutoff); err != nil {
		return fmt.Errorf("failed to reconcile concurrent viewers: %w", err)
	}
	return tx.Commit()
}
