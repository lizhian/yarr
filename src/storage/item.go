package storage

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"

	"github.com/nkanaev/yarr/src/content/htmlutil"
)

type ItemStatus int

const (
	UNREAD ItemStatus = 0
	READ   ItemStatus = 1
)

var StatusRepresentations = map[ItemStatus]string{
	UNREAD: "unread",
	READ:   "read",
}

var StatusValues = map[string]ItemStatus{
	"unread": UNREAD,
	"read":   READ,
}

func (s ItemStatus) MarshalJSON() ([]byte, error) {
	return json.Marshal(StatusRepresentations[s])
}

func (s *ItemStatus) UnmarshalJSON(b []byte) error {
	var str string
	if err := json.Unmarshal(b, &str); err != nil {
		return err
	}
	status, ok := StatusValues[str]
	if !ok {
		return fmt.Errorf("unsupported item status %q", str)
	}
	*s = status
	return nil
}

type MediaLink struct {
	URL         string `json:"url"`
	Type        string `json:"type"`
	Description string `json:"description,omitempty"`
}

type MediaLinks []MediaLink

func (m *MediaLinks) Scan(src any) error {
	switch data := src.(type) {
	case []byte:
		return json.Unmarshal(data, m)
	case string:
		return json.Unmarshal([]byte(data), m)
	default:
		return nil
	}
}

func (m MediaLinks) Value() (driver.Value, error) {
	return json.Marshal(m)
}

type Item struct {
	Id         int64      `json:"id"`
	GUID       string     `json:"guid"`
	FeedId     int64      `json:"feed_id"`
	Title      string     `json:"title"`
	Author     string     `json:"author"`
	Link       string     `json:"link"`
	Content    string     `json:"content,omitempty"`
	Date       time.Time  `json:"date"`
	Status     ItemStatus `json:"status"`
	Favorite   bool       `json:"favorite"`
	MediaLinks MediaLinks `json:"media_links"`
}

type ItemFilter struct {
	FolderID    *int64
	FeedID      *int64
	Status      *ItemStatus
	Favorite    *bool
	Search      *string
	After       *int64
	AfterUnread *bool
	IDs         *[]int64
	SinceID     *int64
	MaxID       *int64
	Before      *time.Time
}

type MarkFilter struct {
	FolderID *int64
	FeedID   *int64
	Search   *string

	Before *time.Time
}

type ItemList []Item

func (list ItemList) Len() int {
	return len(list)
}

func (list ItemList) SortKey(i int) string {
	return list[i].Date.Format(time.RFC3339) + "::" + list[i].GUID
}

func (list ItemList) Less(i, j int) bool {
	return list.SortKey(i) < list.SortKey(j)
}

func (list ItemList) Swap(i, j int) {
	list[i], list[j] = list[j], list[i]
}

func (s *Storage) CreateItems(items []Item) bool {
	return s.writeTx(func(tx *sql.Tx) error {
		_, err := createItemsTx(tx, items, time.Now().UTC())
		return err
	})
}

func createItemsTx(tx *sql.Tx, items []Item, arrivedAt time.Time) (int, error) {
	sort.Sort(ItemList(items))
	created := 0
	for _, item := range items {
		inserted, err := createItemTx(tx, item, arrivedAt)
		if err != nil {
			return 0, err
		}
		if inserted {
			created++
		}
	}
	return created, nil
}

func (s *Storage) CreateRankingModeItem(item Item, rankingMD5 string) bool {
	return s.writeTx(func(tx *sql.Tx) error {
		_, err := createRankingItemTx(tx, item.FeedId, item, rankingMD5, time.Now().UTC())
		return err
	})
}

func createRankingItemTx(tx *sql.Tx, feedID int64, item Item, rankingMD5 string, arrivedAt time.Time) (bool, error) {
	inserted, err := createItemTx(tx, item, arrivedAt)
	if err != nil {
		return false, err
	}
	_, err = tx.Exec(`
		update feeds
		set last_ranking_item = ?, last_ranking_md5 = ?
		where id = ?`, item.GUID, rankingMD5, feedID)
	return inserted, err
}

func createItemTx(tx *sql.Tx, item Item, arrivedAt time.Time) (bool, error) {
	item.Author = strings.TrimSpace(item.Author)
	result, err := tx.Exec(`
		insert into items (
			guid, feed_id, title, link, date,
			content, media_links, author,
			date_arrived, status, favorite
		)
		values (
			?, ?, ?, ?, strftime('%Y-%m-%d %H:%M:%f', ?),
			?, ?, ?,
			?, ?, false
		)
		on conflict (feed_id, guid) do nothing`,
		item.GUID, item.FeedId, item.Title, item.Link, item.Date,
		item.Content, item.MediaLinks, item.Author,
		arrivedAt, UNREAD,
	)
	if err != nil {
		return false, err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if rows == 1 {
		return true, syncSearchItemTx(tx, item)
	}

	if item.Author != "" {
		if _, err := tx.Exec(`update items set author = ? where feed_id = ? and guid = ?`, item.Author, item.FeedId, item.GUID); err != nil {
			return false, err
		}
	}

	if len(item.MediaLinks) == 0 {
		return false, nil
	}
	_, err = tx.Exec(`
		update items
		set media_links = ?
		where feed_id = ? and guid = ?
		  and json_array_length(coalesce(media_links, '[]')) = 0`,
		item.MediaLinks, item.FeedId, item.GUID,
	)
	return false, err
}

func syncSearchItemTx(tx *sql.Tx, item Item) error {
	result, err := tx.Exec(`
		insert into search (title, description, content) values (?, "", ?)`,
		item.Title, htmlutil.ExtractText(item.Content),
	)
	if err != nil {
		return err
	}
	rowID, err := result.LastInsertId()
	if err != nil {
		return err
	}
	_, err = tx.Exec(`update items set search_rowid = ? where feed_id = ? and guid = ?`, rowID, item.FeedId, item.GUID)
	return err
}

func listQueryPredicate(filter ItemFilter, newestFirst bool) (string, []interface{}) {
	cond := make([]string, 0)
	args := make([]interface{}, 0)
	if filter.FolderID != nil {
		cond = append(cond, "i.feed_id in (select id from feeds where folder_id = ?)")
		args = append(args, *filter.FolderID)
	}
	if filter.FeedID != nil {
		cond = append(cond, "i.feed_id = ?")
		args = append(args, *filter.FeedID)
	}
	if filter.Status != nil {
		cond = append(cond, "i.status = ?")
		args = append(args, *filter.Status)
	}
	if filter.Favorite != nil {
		cond = append(cond, "i.favorite = ?")
		args = append(args, *filter.Favorite)
	}
	if filter.Search != nil {
		words := strings.Fields(*filter.Search)
		terms := make([]string, len(words))
		for idx, word := range words {
			terms[idx] = word + "*"
		}

		cond = append(cond, "i.search_rowid in (select rowid from search where search match ?)")
		args = append(args, strings.Join(terms, " "))
	}
	if filter.After != nil {
		compare := ">"
		if newestFirst {
			compare = "<"
		}
		cond = append(cond, fmt.Sprintf("(i.date, i.id) %s (select date, id from items where id = ?)", compare))
		args = append(args, *filter.After)
	}
	if filter.IDs != nil && len(*filter.IDs) > 0 {
		qmarks := make([]string, len(*filter.IDs))
		idargs := make([]interface{}, len(*filter.IDs))
		for i, id := range *filter.IDs {
			qmarks[i] = "?"
			idargs[i] = id
		}
		cond = append(cond, "i.id in ("+strings.Join(qmarks, ",")+")")
		args = append(args, idargs...)
	}
	if filter.SinceID != nil {
		cond = append(cond, "i.id > ?")
		args = append(args, filter.SinceID)
	}
	if filter.MaxID != nil {
		cond = append(cond, "i.id < ?")
		args = append(args, filter.MaxID)
	}
	if filter.Before != nil {
		cond = append(cond, "i.date < ?")
		args = append(args, filter.Before)
	}

	predicate := "1"
	if len(cond) > 0 {
		predicate = strings.Join(cond, " and ")
	}

	return predicate, args
}

func (s *Storage) CountItems(filter ItemFilter) int {
	predicate, args := listQueryPredicate(filter, false)

	var count int
	query := fmt.Sprintf(`
		select count(*)
		from items i
		where %s
		`, predicate)
	err := s.db.QueryRow(query, args...).Scan(&count)
	if err != nil {
		log.Print(err)
		return 0
	}
	return count
}

func (s *Storage) ItemGUIDExists(feedID int64, guid string) bool {
	var exists bool
	err := s.db.QueryRow(`
		select exists (
			select 1
			from items
			where feed_id = ? and guid = ?
		)`,
		feedID, guid,
	).Scan(&exists)
	if err != nil {
		log.Print(err)
		return false
	}
	return exists
}

type itemQueryer interface {
	Query(query string, args ...interface{}) (*sql.Rows, error)
}

const itemSelectColumns = "i.id, i.guid, i.feed_id, i.title, i.link, i.date, i.status, i.favorite, i.media_links, coalesce(i.author, '')"
const selectItem = "select " + itemSelectColumns + ", i.content from items i"

func (i *Item) scanDest() []any {
	return []any{&i.Id, &i.GUID, &i.FeedId, &i.Title, &i.Link, &i.Date,
		&i.Status, &i.Favorite, &i.MediaLinks, &i.Author, &i.Content}
}

func appendItems(result []Item, queryer itemQueryer, filter ItemFilter, limit int, newestFirst bool, withContent bool) []Item {
	predicate, args := listQueryPredicate(filter, newestFirst)

	order := "date desc, id desc"
	if !newestFirst {
		order = "date asc, id asc"
	}
	if filter.IDs != nil || filter.SinceID != nil {
		order = "i.id asc"
	}
	if filter.MaxID != nil {
		order = "i.id desc"
	}

	selectCols := itemSelectColumns + ", '' as content"
	if withContent {
		selectCols = itemSelectColumns + ", i.content"
	}
	query := fmt.Sprintf(`
		select %s
		from items i
		where %s
		order by %s
		limit %d
		`, selectCols, predicate, order, limit)
	rows, err := queryer.Query(query, args...)
	if err != nil {
		log.Print(err)
		return result
	}
	defer rows.Close()
	for rows.Next() {
		n := len(result)
		result = append(result, Item{})
		if err := rows.Scan(result[n].scanDest()...); err != nil {
			log.Print(err)
			return result[:n]
		}
	}
	return result
}

func (s *Storage) ListItems(filter ItemFilter, limit int, newestFirst bool, withContent bool) []Item {
	return appendItems([]Item{}, s.db, filter, limit, newestFirst, withContent)
}

func (s *Storage) ListItemsOrdered(filter ItemFilter, limit int, unreadFirst bool, newestFirst bool, withContent bool) []Item {
	if !unreadFirst || filter.Status != nil {
		if unreadFirst && filter.Status != nil && *filter.Status == READ {
			newestFirst = true
		}
		return s.ListItems(filter, limit, newestFirst, withContent)
	}

	tx, err := s.db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		log.Print(err)
		return []Item{}
	}
	defer tx.Rollback()

	result := make([]Item, 0, limit)
	if filter.AfterUnread == nil || *filter.AfterUnread {
		unread := UNREAD
		unreadFilter := filter
		unreadFilter.Status = &unread
		if filter.AfterUnread == nil {
			unreadFilter.After = nil
		}
		result = appendItems(result, tx, unreadFilter, limit, newestFirst, withContent)
	}

	if len(result) < limit {
		read := READ
		readFilter := filter
		readFilter.Status = &read
		if filter.AfterUnread == nil || *filter.AfterUnread {
			readFilter.After = nil
		}
		result = appendItems(result, tx, readFilter, limit-len(result), true, withContent)
	}
	if err := tx.Commit(); err != nil {
		log.Print(err)
		return []Item{}
	}
	return result
}

func (s *Storage) GetItem(id int64) *Item {
	return s.getItem(selectItem+" where i.id = ?", id)
}

func (s *Storage) GetItemByGUID(feedID int64, guid string) *Item {
	return s.getItem(selectItem+" where i.feed_id = ? and i.guid = ?", feedID, guid)
}

func (s *Storage) getItem(query string, args ...any) *Item {
	i := &Item{}
	if err := s.db.QueryRow(query, args...).Scan(i.scanDest()...); err != nil {
		if err != sql.ErrNoRows {
			log.Print(err)
		}
		return nil
	}
	return i
}

func (s *Storage) UpdateItemStatus(item_id int64, status ItemStatus) bool {
	if status != UNREAD && status != READ {
		return false
	}
	_, err := s.db.Exec(`update items set status = ? where id = ?`, status, item_id)
	return err == nil
}

func (s *Storage) UpdateItemFavorite(itemID int64, favorite bool) bool {
	_, err := s.db.Exec(`update items set favorite = ? where id = ?`, favorite, itemID)
	return err == nil
}

func (s *Storage) MarkItemsRead(filter MarkFilter) bool {
	unread := UNREAD
	predicate, args := listQueryPredicate(ItemFilter{
		Status:   &unread,
		FolderID: filter.FolderID,
		FeedID:   filter.FeedID,
		Search:   filter.Search,
		Before:   filter.Before,
	}, false)
	query := fmt.Sprintf(`
		update items as i set status = %d
		where %s
		`, READ, predicate)
	_, err := s.db.Exec(query, args...)
	if err != nil {
		log.Print(err)
	}
	return err == nil
}

type FeedStat struct {
	FeedId        int64 `json:"feed_id"`
	UnreadCount   int64 `json:"unread"`
	FavoriteCount int64 `json:"favorite"`
}

func (s *Storage) FeedStats() []FeedStat {
	result := make([]FeedStat, 0)
	rows, err := s.db.Query(fmt.Sprintf(`
		select
			feed_id,
			sum(case status when %d then 1 else 0 end),
			sum(case when favorite then 1 else 0 end)
		from items
		group by feed_id
	`, UNREAD))
	if err != nil {
		log.Print(err)
		return result
	}
	for rows.Next() {
		stat := FeedStat{}
		rows.Scan(&stat.FeedId, &stat.UnreadCount, &stat.FavoriteCount)
		result = append(result, stat)
	}
	return result
}

func (s *Storage) SyncSearch() {
	rows, err := s.db.Query(`
		select id, title, content
		from items
		where search_rowid is null;
	`)
	if err != nil {
		log.Print(err)
		return
	}

	items := make([]Item, 0)
	for rows.Next() {
		var item Item
		rows.Scan(&item.Id, &item.Title, &item.Content)
		items = append(items, item)
	}

	for _, item := range items {
		result, err := s.db.Exec(`
			insert into search (title, description, content) values (?, "", ?)`,
			item.Title, htmlutil.ExtractText(item.Content),
		)
		if err != nil {
			log.Print(err)
			return
		}
		if numrows, err := result.RowsAffected(); err == nil && numrows == 1 {
			if rowId, err := result.LastInsertId(); err == nil {
				s.db.Exec(
					`update items set search_rowid = ? where id = ?`,
					rowId, item.Id,
				)
			}
		}
	}
}

// Delete old articles from the database to cleanup space.
//
// The rules:
//   - Never delete unread or favorite entries.
//   - Keep up to the configured number of read entries for each feed.
func (s *Storage) DeleteOldItems() {
	keepLimit := s.GetSettingsValueInt64("read_items_keep_limit")
	rows, err := s.db.Query(`
		select
			i.feed_id,
			count(*) as num_items
		from items i
			where status = ? and not favorite
		group by i.feed_id
		having num_items > ?
	`, READ, keepLimit)
	if err != nil {
		log.Print(err)
		return
	}

	feedIDs := make([]int64, 0)
	for rows.Next() {
		var feedId, numItems int64
		if err := rows.Scan(&feedId, &numItems); err != nil {
			rows.Close()
			log.Print(err)
			return
		}
		feedIDs = append(feedIDs, feedId)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		log.Print(err)
		return
	}
	rows.Close()

	for _, feedId := range feedIDs {
		result, err := s.db.Exec(`
			delete from items
			where id in (
				select i.id
				from items i
					where i.feed_id = ? and status = ? and not favorite
				order by date desc, id desc
				limit -1 offset ?
			)
			`,
			feedId,
			READ,
			keepLimit,
		)
		if err != nil {
			log.Print(err)
			return
		}
		numDeleted, err := result.RowsAffected()
		if err != nil {
			log.Print(err)
			return
		}
		if numDeleted > 0 {
			log.Printf("Deleted %d old items (feed: %d)", numDeleted, feedId)
		}
	}
}
