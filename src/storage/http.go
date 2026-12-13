package storage

import (
	"database/sql"
	"errors"
	"log"
	"time"
)

type HTTPState struct {
	FeedID        int64
	LastRefreshed time.Time

	LastModified string
	Etag         string
}

func (s *Storage) ListHTTPStates() map[int64]HTTPState {
	result := make(map[int64]HTTPState)
	rows, err := s.db.Query(`select feed_id, last_refreshed, last_modified, etag from http_states`)
	if err != nil {
		log.Print(err)
		return result
	}
	defer rows.Close()
	for rows.Next() {
		var state HTTPState
		err = rows.Scan(
			&state.FeedID,
			&state.LastRefreshed,
			&state.LastModified,
			&state.Etag,
		)
		if err != nil {
			log.Print(err)
			return result
		}
		result[state.FeedID] = state
	}
	return result
}

func (s *Storage) GetHTTPState(feedID int64) *HTTPState {
	row := s.db.QueryRow(`
		select feed_id, last_refreshed, last_modified, etag
		from http_states where feed_id = ?
	`, feedID)

	var state HTTPState
	err := row.Scan(
		&state.FeedID,
		&state.LastRefreshed,
		&state.LastModified,
		&state.Etag,
	)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			log.Print(err)
		}
		return nil
	}
	return &state
}

const setHTTPStateSQL = `
	insert into http_states (feed_id, last_modified, etag, last_refreshed)
	values (?, ?, ?, datetime())
	on conflict (feed_id) do update set
		last_modified = excluded.last_modified,
		etag = excluded.etag,
		last_refreshed = excluded.last_refreshed`

func (s *Storage) SetHTTPState(feedID int64, lastModified, etag string) {
	if _, err := s.db.Exec(setHTTPStateSQL, feedID, lastModified, etag); err != nil {
		log.Print(err)
	}
}
