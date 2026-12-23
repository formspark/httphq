package database

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type Request struct {
	UUID        string         `json:"uuid" gorm:"primaryKey"`
	EndpointID  string         `json:"endpointId" gorm:"index:idx_requests_endpoint_id_created_at,priority:1"`
	IP          string         `json:"ip" gorm:"index"`
	Method      string         `json:"method"`
	Path        string         `json:"path"`
	QueryString string         `json:"queryString"`
	Body        string         `json:"body"`
	CreatedAt   time.Time      `json:"createdAt" gorm:"index;index:idx_requests_endpoint_id_created_at,priority:2"`
	Headers     datatypes.JSON `json:"headers"`
}

var DB *gorm.DB

// logQueryError records a failed query without any of its values. A count
// answers with zero rather than an error: the caller is a request handler that
// still has to respond, and the count only describes what it responds with. A
// write also returns its error, because the caller must not tell a sender or a
// viewer that something was stored or deleted when it was not.
func logQueryError(ctx context.Context, result *gorm.DB, message string, attrs ...any) {
	if result.Error == nil {
		return
	}
	slog.ErrorContext(ctx, message, append([]any{"err", result.Error}, attrs...)...)
}

// Connect opens the store and brings the schema up to date, publishing it as DB
// only once both have succeeded. There is nothing to serve without somewhere
// to write captures, so the caller treats an error here as fatal; the package
// returns it rather than ending the process, so the failure can be tested.
func Connect(dsn string) (*gorm.DB, error) {
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		// GORM's default logger prints slow and failed statements to stdout with
		// every bound value inlined, which for a capture means its headers and
		// body. Failures are reported by logQueryError instead.
		Logger: logger.Discard,
		// Every write here is a single statement, so GORM's wrapping transaction
		// adds nothing. It also outlives a commit that fails, leaving the pooled
		// connection holding the write lock.
		SkipDefaultTransaction: true,
	})
	if err != nil {
		return nil, fmt.Errorf("open the database: %w", err)
	}
	if err := db.AutoMigrate(&Request{}); err != nil {
		return nil, fmt.Errorf("migrate the database: %w", err)
	}

	DB = db
	slog.Info("database connected and migrated")
	return DB, nil
}

// Close closes the connection pool behind DB. The last connection to close
// checkpoints SQLite's write-ahead log into the database file.
func Close() error {
	sqlDB, err := DB.DB()
	if err != nil {
		return fmt.Errorf("reach the connection pool: %w", err)
	}
	return sqlDB.Close()
}

func CountRequests(ctx context.Context) int64 {
	var count int64
	result := DB.Model(&Request{}).Count(&count)
	logQueryError(ctx, result, "count requests failed")
	return count
}

// CountRequestsForEndpointID counts everything stored for an endpoint,
// ignoring any search. The listing is both filtered and windowed, so it is the
// only way to say how much a control that acts on the whole endpoint will
// affect.
func CountRequestsForEndpointID(ctx context.Context, endpointID string) int64 {
	var count int64
	result := DB.Model(&Request{}).Where(&Request{EndpointID: endpointID}).Count(&count)
	logQueryError(ctx, result, "count requests for endpoint failed")
	return count
}

// Page is one window of an endpoint's captures. Matched is how many captures the
// window covers, including those left out of Requests by the body budget.
type Page struct {
	Requests []Request
	Matched  int
}

// Window bounds a page: at most Limit captures, whose bodies add up to at most
// BodyBudget bytes unless the first capture alone exceeds it.
type Window struct {
	Limit      int
	BodyBudget int
}

// pageEntry is a capture's place in a page, known before its body is loaded.
type pageEntry struct {
	UUID      string
	BodyBytes int
	Matched   bool
}

// GetRequestsForEndpointID returns a window of an endpoint's captures. A zero
// `since` means no cursor. The caller's context bounds the queries, and a
// listing that fails returns the error: an empty page would move a poller's
// cursor past captures it was never handed.
//
// The window is chosen from body sizes alone and only then loaded, so a page of
// large captures never has to fit in memory whole. Both reads share one
// transaction, so a capture deleted in between cannot leave a gap in the page.
func GetRequestsForEndpointID(
	ctx context.Context, endpointID string, search string, since time.Time, window Window,
) (Page, error) {
	var page Page
	err := DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		entries, err := matchingEntries(pageQuery(tx, endpointID, search, since), window.Limit)
		if err != nil {
			return err
		}
		page.Matched = len(entries)
		return loadInOrder(tx, uuidsWithinBudget(entries, window.BodyBudget), &page.Requests)
	})
	if err != nil {
		slog.ErrorContext(ctx, "get requests failed", "err", err)
		return Page{}, err
	}
	return page, nil
}

// matchingEntries reads a page query up to its limit of matches.
func matchingEntries(query *gorm.DB, limit int) ([]pageEntry, error) {
	rows, err := query.Rows()
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	return scanMatching(query, rows, limit)
}

func scanMatching(query *gorm.DB, rows *sql.Rows, limit int) ([]pageEntry, error) {
	var entries []pageEntry
	for len(entries) < limit && rows.Next() {
		var entry pageEntry
		if err := query.ScanRows(rows, &entry); err != nil {
			return nil, err
		}
		entries = appendMatched(entries, entry)
	}
	return entries, rows.Err()
}

func appendMatched(entries []pageEntry, entry pageEntry) []pageEntry {
	if !entry.Matched {
		return entries
	}
	return append(entries, entry)
}

// pageQuery walks an endpoint's captures in the order a listing hands them out,
// saying of each whether the search matches it.
//
// The match is a column rather than a condition so that the walk can be
// stopped. The driver heeds a context only between rows, and a condition that
// nothing meets yields no row until it has read every body. The index over
// endpoint and time is part of that: without it the walk is sorted first, which
// evaluates every row before the first one comes back.
//
// The ordering flips with the cursor, and that is a correctness rule rather
// than a preference. A cursored caller reads a stream it intends to consume
// whole, so it has to be handed the OLDEST unseen page: with DESC and a full
// page, a burst larger than the limit returns the newest captures, the caller's
// cursor advances past the rest, and nothing ever goes back for them. ASC hands
// out the backlog in order and the next call resumes where this page ended.
func pageQuery(tx *gorm.DB, endpointID string, search string, since time.Time) *gorm.DB {
	query := tx.Model(&Request{}).
		// Cast because length counts characters of text, up to the first NUL.
		Select("uuid, length(CAST(body AS BLOB)) AS body_bytes, "+
			"(? = '' OR headers LIKE ? OR query_string LIKE ? OR body LIKE ?) AS matched",
			search, "%"+search+"%", "%"+search+"%", "%"+search+"%").
		Where(&Request{EndpointID: endpointID})

	if since.IsZero() {
		return query.Order("created_at DESC")
	}
	// UTC to match how CreateRequest stores the column. A bound value keeps
	// whatever zone it arrives in, and the comparison is textual.
	return query.Where("created_at > ?", since.UTC()).Order("created_at ASC")
}

// uuidsWithinBudget names the longest prefix of a page whose bodies fit the
// budget, and never less than the first capture.
func uuidsWithinBudget(entries []pageEntry, budget int) []string {
	uuids := make([]string, 0, len(entries))
	used := 0
	for i, entry := range entries {
		used += entry.BodyBytes
		if i > 0 && used > budget {
			break
		}
		uuids = append(uuids, entry.UUID)
	}
	return uuids
}

// loadInOrder reads the named captures into items, in the order they are named.
func loadInOrder(tx *gorm.DB, uuids []string, items *[]Request) error {
	if err := tx.Where("uuid IN ?", uuids).Find(items).Error; err != nil {
		return err
	}
	slices.SortFunc(*items, func(a, b Request) int {
		return slices.Index(uuids, a.UUID) - slices.Index(uuids, b.UUID)
	})
	return nil
}

// CreateRequest stores a capture, stamping it if the caller did not.
//
// CreatedAt is forced to UTC because SQLite has no date type and this column is
// compared and ordered as text. A row written with a +02:00 offset is ranked
// against one written with +00:00 by their digits rather than their instants,
// so a single row in the wrong zone breaks both `created_at > ?` and
// `ORDER BY created_at` for every row around it. Normalising on the way in is
// what lets the rest of this file treat those clauses as chronological.
func CreateRequest(ctx context.Context, request *Request) error {
	if request.CreatedAt.IsZero() {
		request.CreatedAt = time.Now()
	}
	request.CreatedAt = request.CreatedAt.UTC()

	result := DB.Create(&request)
	logQueryError(ctx, result, "create request failed")
	return result.Error
}

func DeleteRequestsForEndpointID(ctx context.Context, endpointID string) error {
	result := DB.Where(&Request{EndpointID: endpointID}).Delete(&Request{})
	logQueryError(ctx, result, "delete requests failed")
	return result.Error
}

func DeleteRequestForUUID(ctx context.Context, UUID string) error {
	result := DB.Where(&Request{UUID: UUID}).Delete(&Request{})
	logQueryError(ctx, result, "delete request failed")
	return result.Error
}

func DeleteOldRequests(ctx context.Context, threshold time.Time) {
	// UTC for the same reason as the cursor in GetRequestsForEndpointID: the
	// comparison is textual, so both sides have to agree on a zone.
	result := DB.Where("created_at < ?", threshold.UTC()).Delete(&Request{})
	logQueryError(ctx, result, "delete old requests failed")
	slog.InfoContext(ctx, "deleted old requests", "count", result.RowsAffected)
}
