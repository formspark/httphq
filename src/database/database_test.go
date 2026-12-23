package database_test

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"math"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/datatypes"
	"gorm.io/gorm/logger"

	"httphq/src/database"
)

// freshDB gives a test its own empty in-memory database, so no test depends on
// what another one left behind.
func freshDB(t *testing.T) {
	t.Helper()
	_, err := database.Connect(":memory:")
	require.NoError(t, err)
}

// captureLogs points the process logger at a buffer for one test. Every
// operation here answers with a zero value, so a failure it ran into is
// reported through the logs or nowhere, and this is the only way to read it.
// The logger is process-wide, so it is restored before the next test.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var out bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&out, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &out
}

// requestOption customises a fixture request. Only the fields a test asserts on
// need naming at the call site; everything else stays at a valid default.
type requestOption func(*database.Request)

func withEndpointID(id string) requestOption {
	return func(r *database.Request) { r.EndpointID = id }
}

func withBody(body string) requestOption {
	return func(r *database.Request) { r.Body = body }
}

func withHeaders(json string) requestOption {
	return func(r *database.Request) { r.Headers = datatypes.JSON(json) }
}

func withQueryString(query string) requestOption {
	return func(r *database.Request) { r.QueryString = query }
}

func withCreatedAt(at time.Time) requestOption {
	return func(r *database.Request) { r.CreatedAt = at }
}

// storeRequest writes a valid request and returns it. The defaults are
// deliberately uninteresting: a test that cares about a field sets it.
func storeRequest(t *testing.T, uuid string, options ...requestOption) database.Request {
	t.Helper()
	request := database.Request{
		UUID:       uuid,
		EndpointID: "test-id",
		IP:         "test-ip",
		Method:     "GET",
		Path:       "/test",
		Body:       "test-body",
		Headers:    datatypes.JSON(`{ "Test": "Test-Header" }`),
	}
	for _, option := range options {
		option(&request)
	}
	require.NoError(t, database.CreateRequest(t.Context(), &request))
	return request
}

// window bounds a page by count alone, for the tests that are not about bodies.
func window(limit int) database.Window {
	return database.Window{Limit: limit, BodyBudget: math.MaxInt}
}

func listed(t *testing.T, endpointID, search string, since time.Time, limit int) []database.Request {
	t.Helper()
	page, err := database.GetRequestsForEndpointID(t.Context(), endpointID, search, since, window(limit))
	require.NoError(t, err)
	return page.Requests
}

func TestConnect(t *testing.T) {
	t.Run("migrates every table the application needs", func(t *testing.T) {
		freshDB(t)

		var tables []string
		database.DB.Raw(`SELECT name FROM sqlite_schema WHERE type = 'table' ORDER BY name`).Scan(&tables)
		assert.Equal(t, []string{"requests"}, tables)
	})

	t.Run("publishes the store it opened and returns it", func(t *testing.T) {
		db, err := database.Connect("file:" + filepath.Join(t.TempDir(), "store.db"))

		require.NoError(t, err)
		assert.Same(t, db, database.DB)
	})

	// The caller decides what an unusable store means for the process, so the
	// package reports the failure and leaves the store it had in place.
	t.Run("returns an error and keeps the previous store when the file cannot be opened", func(t *testing.T) {
		freshDB(t)
		previous := database.DB

		_, err := database.Connect("file:" + filepath.Join(t.TempDir(), "missing", "store.db"))

		require.Error(t, err)
		assert.Same(t, previous, database.DB)
	})
}

func TestClose(t *testing.T) {
	t.Run("closes the pool, so a later query fails", func(t *testing.T) {
		freshDB(t)

		require.NoError(t, database.Close())

		assert.Error(t, database.DB.Exec("SELECT 1").Error)
	})
}

// A count answers with zero rather than an error, because the caller is a request
// handler that still has to respond. That makes a broken store indistinguishable
// from an empty one there, so the log line is the only report there is and it
// has to be there. A listing also returns its error.
func TestBrokenStore(t *testing.T) {
	t.Run("a failed query answers empty and reports itself to the logs", func(t *testing.T) {
		freshDB(t)
		logs := captureLogs(t)
		require.NoError(t, database.DB.Migrator().DropTable(&database.Request{}))

		assert.Equal(t, int64(0), database.CountRequests(t.Context()))
		assert.Contains(t, logs.String(), "count requests failed")
	})

	t.Run("a failed listing returns the error and no requests at all", func(t *testing.T) {
		freshDB(t)
		logs := captureLogs(t)
		require.NoError(t, database.DB.Migrator().DropTable(&database.Request{}))

		listed, err := database.GetRequestsForEndpointID(t.Context(), "any-endpoint", "", time.Time{}, window(10))

		require.Error(t, err, "an empty page would move a poller past captures it never saw")
		assert.Empty(t, listed.Requests, "a caller must not be handed a half-read page")
		assert.Contains(t, logs.String(), "get requests failed")
		assert.NotContains(t, logs.String(), "any-endpoint",
			"endpoint IDs grant access to captured requests")
	})
}

// A write is different: its caller tells a sender or a viewer that something
// was stored or deleted, so a write the store refused has to say so.
func TestBrokenStoreWrites(t *testing.T) {
	writes := map[string]func() error{
		"create": func() error {
			return database.CreateRequest(context.Background(), &database.Request{UUID: "broken-uuid"})
		},
		"delete every capture": func() error {
			return database.DeleteRequestsForEndpointID(context.Background(), "any-endpoint")
		},
		"delete one capture": func() error {
			return database.DeleteRequestForUUID(context.Background(), "broken-uuid")
		},
	}
	for name, write := range writes {
		t.Run(name+" returns the store's error", func(t *testing.T) {
			freshDB(t)
			captureLogs(t)
			require.NoError(t, database.DB.Migrator().DropTable(&database.Request{}))

			assert.Error(t, write())
		})
	}
}

// GORM's own logger writes slow and failed statements to stdout with their
// bound values inlined, which for a capture is its headers and body, and it
// does so outside slog's redaction. The store has to run with it discarded.
func TestStoreLogging(t *testing.T) {
	t.Run("the store discards GORM's own statement log", func(t *testing.T) {
		freshDB(t)

		assert.Equal(t, logger.Discard, database.DB.Logger)
	})
}

func TestCountRequests(t *testing.T) {
	t.Run("returns zero when nothing is stored", func(t *testing.T) {
		freshDB(t)

		assert.Equal(t, int64(0), database.CountRequests(t.Context()))
	})

	t.Run("counts every stored request", func(t *testing.T) {
		freshDB(t)

		const stored = 3
		for i := range stored {
			storeRequest(t, fmt.Sprint(i), withEndpointID(fmt.Sprint(i)))
		}

		assert.Equal(t, int64(stored), database.CountRequests(t.Context()))
	})
}

func TestCountRequestsForEndpointID(t *testing.T) {
	t.Run("counts only the named endpoint's requests", func(t *testing.T) {
		freshDB(t)

		storeRequest(t, "uuid-1", withEndpointID("wanted"))
		storeRequest(t, "uuid-2", withEndpointID("wanted"))
		storeRequest(t, "uuid-3", withEndpointID("other"))

		assert.Equal(t, int64(2), database.CountRequestsForEndpointID(t.Context(), "wanted"))
	})

	t.Run("returns zero for an endpoint with no traffic", func(t *testing.T) {
		freshDB(t)

		assert.Equal(t, int64(0), database.CountRequestsForEndpointID(t.Context(), "never-used"))
	})
}

func TestGetRequestsForEndpointID(t *testing.T) {
	t.Run("returns an empty slice when nothing is stored", func(t *testing.T) {
		freshDB(t)

		assert.Equal(t, []database.Request{},
			listed(t, "test-id", "", time.Time{}, 32))
	})

	t.Run("round-trips every stored field", func(t *testing.T) {
		freshDB(t)

		stored := storeRequest(t, "uuid-1",
			withBody("test-body-1"),
			withHeaders(`{ "Test": "Test-Header-1" }`),
			withQueryString("a=1"))

		items := listed(t, stored.EndpointID, "", time.Time{}, 1)

		assert.Len(t, items, 1)
		assert.Equal(t, stored.UUID, items[0].UUID)
		assert.Equal(t, stored.EndpointID, items[0].EndpointID)
		assert.Equal(t, stored.IP, items[0].IP)
		assert.Equal(t, stored.Method, items[0].Method)
		assert.Equal(t, stored.Path, items[0].Path)
		assert.Equal(t, stored.QueryString, items[0].QueryString)
		assert.Equal(t, stored.Body, items[0].Body)
		assert.Equal(t, stored.Headers, items[0].Headers)
		assert.Equal(t, time.Now().UTC().Format(time.ANSIC), items[0].CreatedAt.UTC().Format(time.ANSIC))
	})

	t.Run("returns only the requested endpoint's requests", func(t *testing.T) {
		freshDB(t)

		storeRequest(t, "uuid-1", withEndpointID("wanted"))
		storeRequest(t, "uuid-2", withEndpointID("wanted"))
		storeRequest(t, "uuid-3", withEndpointID("other"))

		assert.Len(t, listed(t, "wanted", "", time.Time{}, 32), 2)
	})

	t.Run("orders newest first", func(t *testing.T) {
		freshDB(t)

		storeRequest(t, "uuid-1", withBody("older"))
		storeRequest(t, "uuid-2", withBody("newer"))

		items := listed(t, "test-id", "", time.Time{}, 32)

		assert.Equal(t, "newer", items[0].Body)
		assert.Equal(t, "older", items[1].Body)
	})

	t.Run("never returns more than the limit", func(t *testing.T) {
		freshDB(t)

		storeRequest(t, "uuid-1")
		storeRequest(t, "uuid-2")

		assert.Len(t, listed(t, "test-id", "", time.Time{}, 1), 1)
	})

	t.Run("an empty search applies no filtering", func(t *testing.T) {
		freshDB(t)

		storeRequest(t, "uuid-1", withBody("alpha"))
		storeRequest(t, "uuid-2", withBody("beta"))

		assert.Len(t, listed(t, "test-id", "", time.Time{}, 32), 2)
	})

	t.Run("searches the body", func(t *testing.T) {
		freshDB(t)

		storeRequest(t, "uuid-1", withBody("test-body-1"))
		storeRequest(t, "uuid-2", withBody("test-body-2"))

		assert.Len(t, listed(t, "test-id", "test-body", time.Time{}, 32), 2)
		assert.Len(t, listed(t, "test-id", "test-body-1", time.Time{}, 32), 1)
	})

	t.Run("searches the headers", func(t *testing.T) {
		freshDB(t)

		storeRequest(t, "uuid-1", withHeaders(`{ "Test": "Test-Header-1" }`))
		storeRequest(t, "uuid-2", withHeaders(`{ "Test": "Test-Header-2" }`))

		assert.Len(t, listed(t, "test-id", "Test-Header", time.Time{}, 32), 2)
		assert.Len(t, listed(t, "test-id", "Test-Header-1", time.Time{}, 32), 1)
	})

	t.Run("searches the query string", func(t *testing.T) {
		freshDB(t)

		storeRequest(t, "uuid-1", withQueryString("event=charge.succeeded"))
		storeRequest(t, "uuid-2", withQueryString("event=charge.failed"))

		assert.Len(t, listed(t, "test-id", "event=charge", time.Time{}, 32), 2)
		assert.Len(t, listed(t, "test-id", "charge.failed", time.Time{}, 32), 1)
	})

	t.Run("a search that matches nothing returns an empty slice", func(t *testing.T) {
		freshDB(t)

		storeRequest(t, "uuid-1", withBody("alpha"))

		assert.Empty(t, listed(t, "test-id", "no-such-term", time.Time{}, 32))
	})
}

// uuidsOf names the captures in a page, in the order they came back. Ordering
// is half of what the cursor guarantees, so the assertions have to see it.
func uuidsOf(requests []database.Request) []string {
	uuids := make([]string, 0, len(requests))
	for _, request := range requests {
		uuids = append(uuids, request.UUID)
	}
	return uuids
}

// drainWithCursor reads an endpoint's whole stream the way a poller does: a page
// at a time, advancing the cursor to the last capture it was handed, until a
// page comes back empty. Returns the UUIDs it was given, in order, and how many
// calls it took.
func drainWithCursor(t *testing.T, endpointID string, cursor time.Time, limit int) ([]string, int) {
	t.Helper()

	var seen []string
	calls := 0
	for {
		page := listed(t, endpointID, "", cursor, limit)
		if len(page) == 0 {
			return seen, calls
		}
		calls++
		require.Less(t, calls, 10, "the drain is not converging")
		seen = append(seen, uuidsOf(page)...)
		cursor = page[len(page)-1].CreatedAt
	}
}

func TestGetRequestsForEndpointIDSince(t *testing.T) {
	// A fixed base keeps the ordering assertions readable and keeps the rows
	// clear of time.Now(), so nothing depends on how fast the test runs.
	base := time.Date(2026, 8, 9, 12, 0, 0, 0, time.UTC)
	at := func(offset time.Duration) time.Time { return base.Add(offset) }

	t.Run("returns only captures strictly newer than the cursor", func(t *testing.T) {
		freshDB(t)

		storeRequest(t, "before", withCreatedAt(at(-time.Minute)))
		storeRequest(t, "on-the-cursor", withCreatedAt(base))
		storeRequest(t, "after", withCreatedAt(at(time.Minute)))

		items := listed(t, "test-id", "", base, 32)

		assert.Equal(t, []string{"after"}, uuidsOf(items))
	})

	t.Run("returns them oldest first", func(t *testing.T) {
		freshDB(t)

		storeRequest(t, "third", withCreatedAt(at(3*time.Minute)))
		storeRequest(t, "first", withCreatedAt(at(time.Minute)))
		storeRequest(t, "second", withCreatedAt(at(2*time.Minute)))

		items := listed(t, "test-id", "", base, 32)

		assert.Equal(t, []string{"first", "second", "third"}, uuidsOf(items))
	})

	t.Run("a zero cursor still returns newest first", func(t *testing.T) {
		freshDB(t)

		storeRequest(t, "older", withCreatedAt(at(time.Minute)))
		storeRequest(t, "newer", withCreatedAt(at(2*time.Minute)))

		items := listed(t, "test-id", "", time.Time{}, 32)

		assert.Equal(t, []string{"newer", "older"}, uuidsOf(items))
	})

	t.Run("a zero cursor is still limited", func(t *testing.T) {
		freshDB(t)

		storeRequest(t, "older", withCreatedAt(at(time.Minute)))
		storeRequest(t, "newer", withCreatedAt(at(2*time.Minute)))

		assert.Len(t, listed(t, "test-id", "", time.Time{}, 1), 1)
	})

	t.Run("the search and the cursor compose", func(t *testing.T) {
		freshDB(t)

		storeRequest(t, "old-match", withBody("alpha"), withCreatedAt(at(-time.Minute)))
		storeRequest(t, "new-miss", withBody("beta"), withCreatedAt(at(time.Minute)))
		storeRequest(t, "new-match", withBody("alpha"), withCreatedAt(at(2*time.Minute)))

		items := listed(t, "test-id", "alpha", base, 32)

		assert.Equal(t, []string{"new-match"}, uuidsOf(items))
	})

	t.Run("the cursor is scoped to its endpoint", func(t *testing.T) {
		freshDB(t)

		storeRequest(t, "wanted", withCreatedAt(at(time.Minute)))
		storeRequest(t, "other", withEndpointID("other-id"), withCreatedAt(at(time.Minute)))

		items := listed(t, "test-id", "", base, 32)

		assert.Equal(t, []string{"wanted"}, uuidsOf(items))
	})

	// The one that matters. With DESC and a full page, a burst larger than the
	// limit hands back its newest captures, the caller's cursor advances past
	// everything older, and the backlog is never served. Draining has to reach
	// every capture exactly once.
	t.Run("a burst larger than the limit drains with nothing lost or repeated", func(t *testing.T) {
		freshDB(t)

		const (
			burst = 25
			limit = 10
		)
		// The expectation is built from the same names that were stored, in the
		// order they were stored, so the assertion cannot drift from the fixture.
		want := make([]string, 0, burst)
		for i := range burst {
			uuid := fmt.Sprintf("capture-%02d", i)
			want = append(want, uuid)
			storeRequest(t, uuid, withCreatedAt(at(time.Duration(i)*time.Second)))
		}

		seen, calls := drainWithCursor(t, "test-id", base.Add(-time.Second), limit)

		assert.Equal(t, want, seen, "every capture exactly once, in order")
		assert.Equal(t, 3, calls, "25 captures at 10 a page is three pages")
	})
}

func TestGetRequestsForEndpointIDWindow(t *testing.T) {
	stored := func(t *testing.T, bodies ...string) {
		t.Helper()
		freshDB(t)
		for i, body := range bodies {
			storeRequest(t, fmt.Sprintf("capture-%d", i), withBody(body))
		}
	}
	page := func(t *testing.T, budget int) database.Page {
		t.Helper()
		page, err := database.GetRequestsForEndpointID(t.Context(), "test-id", "",
			time.Unix(0, 0), database.Window{Limit: 10, BodyBudget: budget})
		require.NoError(t, err)
		return page
	}

	t.Run("bodies that exactly fill the budget are all returned", func(t *testing.T) {
		stored(t, "12345", "12345", "1")

		assert.Equal(t, []string{"capture-0", "capture-1"}, uuidsOf(page(t, 10).Requests))
		assert.Equal(t, 3, page(t, 10).Matched, "the caller has to know the page was cut")
	})

	t.Run("a first capture over the budget is returned on its own", func(t *testing.T) {
		stored(t, "12345", "1")

		assert.Equal(t, []string{"capture-0"}, uuidsOf(page(t, 2).Requests))
	})

	// SQLite's length stops at a NUL and counts characters, so a size taken from
	// it would let a page of such bodies past the budget.
	t.Run("a body is sized in bytes, past any NUL", func(t *testing.T) {
		stored(t, "\x00\x00\x00\x00", "é", "1")

		assert.Equal(t, []string{"capture-0", "capture-1"}, uuidsOf(page(t, 6).Requests))
		assert.Equal(t, []string{"capture-0"}, uuidsOf(page(t, 5).Requests))
	})

	t.Run("a context that has ended fails the listing", func(t *testing.T) {
		stored(t, "body")
		captureLogs(t)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		_, err := database.GetRequestsForEndpointID(ctx, "test-id", "", time.Time{}, window(10))

		assert.ErrorIs(t, err, context.Canceled)
	})
}

func TestCreateRequest(t *testing.T) {
	t.Run("stores a retrievable request stamped with the current time", func(t *testing.T) {
		freshDB(t)

		storeRequest(t, "test-uuid")

		items := listed(t, "test-id", "", time.Time{}, 1)

		assert.Equal(t, "test-uuid", items[0].UUID)
		assert.Equal(t, time.Now().UTC().Format(time.ANSIC), items[0].CreatedAt.UTC().Format(time.ANSIC))
	})

	// created_at is compared and ordered as text, so a row carrying a zone
	// offset would be ranked against the others by its digits rather than its
	// instant. Every write normalises, whatever zone the caller was holding.
	t.Run("stamps in UTC whatever zone the caller supplies", func(t *testing.T) {
		freshDB(t)

		brussels, err := time.LoadLocation("Europe/Brussels")
		require.NoError(t, err)
		stamp := time.Date(2026, 8, 8, 19, 36, 13, 0, brussels)

		storeRequest(t, "zoned-uuid", withCreatedAt(stamp))

		items := listed(t, "test-id", "", time.Time{}, 1)

		assert.Equal(t, time.UTC, items[0].CreatedAt.Location())
		assert.True(t, stamp.Equal(items[0].CreatedAt), "the instant must survive the conversion")
	})
}

func TestDeleteRequestsForEndpointID(t *testing.T) {
	t.Run("deletes only the named endpoint's requests", func(t *testing.T) {
		freshDB(t)

		storeRequest(t, "test-uuid-1", withEndpointID("delete-id"))
		storeRequest(t, "test-uuid-2", withEndpointID("keep-id"))

		require.NoError(t, database.DeleteRequestsForEndpointID(t.Context(), "delete-id"))

		assert.Equal(t, int64(1), database.CountRequests(t.Context()))
		assert.Equal(t, "keep-id",
			listed(t, "keep-id", "", time.Time{}, 1)[0].EndpointID)
	})
}

func TestDeleteRequestForUUID(t *testing.T) {
	t.Run("deletes only the named request", func(t *testing.T) {
		freshDB(t)

		storeRequest(t, "delete-uuid")
		storeRequest(t, "keep-uuid")

		require.NoError(t, database.DeleteRequestForUUID(t.Context(), "delete-uuid"))

		assert.Equal(t, int64(1), database.CountRequests(t.Context()))
		assert.Equal(t, "keep-uuid",
			listed(t, "test-id", "", time.Time{}, 1)[0].UUID)
	})
}

func TestDeleteOldRequests(t *testing.T) {
	threshold := time.Now().Add(-4 * time.Hour)

	t.Run("deletes requests created before the threshold", func(t *testing.T) {
		freshDB(t)

		storeRequest(t, "uuid-delete", withCreatedAt(threshold.Add(-time.Hour)))

		database.DeleteOldRequests(t.Context(), threshold)

		assert.Equal(t, int64(0), database.CountRequests(t.Context()))
	})

	t.Run("keeps requests created after the threshold", func(t *testing.T) {
		freshDB(t)

		storeRequest(t, "uuid-keep", withCreatedAt(threshold.Add(time.Hour)))

		database.DeleteOldRequests(t.Context(), threshold)

		assert.Equal(t, int64(1), database.CountRequests(t.Context()))
	})
}
