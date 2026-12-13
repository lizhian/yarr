package storage

import (
	"database/sql"
	"time"
)

type FeedRefreshUpdate struct {
	FeedID         int64
	UpdateMetadata bool
	Title          string
	Link           string
	FeedLink       string
	Items          []Item
	UpdateFeedSize bool
	FeedSize       int
	RankingItem    *Item
	RankingMD5     string
	LastModified   string
	Etag           string
}

func (s *Storage) ApplyFeedRefresh(update FeedRefreshUpdate) (int, bool) {
	var created int
	ok := s.writeTx(func(tx *sql.Tx) error {
		if update.UpdateMetadata {
			if err := updateFeedMetadataTx(tx, update.FeedID, update.Title, update.Link, update.FeedLink); err != nil {
				return err
			}
		}

		arrivedAt := time.Now().UTC()
		var err error
		created, err = createItemsTx(tx, update.Items, arrivedAt)
		if err != nil {
			return err
		}
		if update.UpdateFeedSize {
			if _, err := tx.Exec(setFeedSizeSQL, update.FeedID, update.FeedSize); err != nil {
				return err
			}
		}
		if update.RankingItem != nil {
			inserted, err := createRankingItemTx(tx, update.FeedID, *update.RankingItem, update.RankingMD5, arrivedAt)
			if err != nil {
				return err
			}
			if inserted {
				created++
			}
		}

		if _, err := tx.Exec(setHTTPStateSQL, update.FeedID, update.LastModified, update.Etag); err != nil {
			return err
		}
		_, err = tx.Exec(`delete from feed_errors where feed_id = ?`, update.FeedID)
		return err
	})
	if !ok {
		return 0, false
	}
	return created, true
}
