package main

import (
	"encoding/json"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/datatypes"

	"httphq/src/database"
)

func TestHandleHealth(t *testing.T) {
	t.Run("answers 200 so a platform probe can reach it", func(t *testing.T) {
		assert.Equal(t, http.StatusOK, get(t, "/api/health").StatusCode)
	})

	t.Run("names the build it is running", func(t *testing.T) {
		assert.JSONEq(t, `{"ok":true,"version":"dev"}`, bodyOf(t, get(t, "/api/health")))
	})
}

func TestHandleDebug(t *testing.T) {
	t.Run("reports process state and no captured data", func(t *testing.T) {
		response := get(t, "/api/debug")
		require.Equal(t, http.StatusOK, response.StatusCode)

		var payload map[string]any
		require.NoError(t, json.Unmarshal([]byte(bodyOf(t, response)), &payload))

		assert.Contains(t, payload, "host")
		assert.Contains(t, payload, "requests")
		assert.Equal(t, false, payload["isProduction"])
		assert.Equal(t, float64(0), payload["sockets"])
	})
}

// The listing orders newest-first or oldest-first depending on whether it was
// given a cursor, so neither end of the page is reliably the newest.
func TestNewestCreatedAt(t *testing.T) {
	base := time.Date(2026, 8, 9, 12, 0, 0, 0, time.UTC)
	at := func(offset time.Duration) database.Request {
		return database.Request{CreatedAt: base.Add(offset)}
	}

	t.Run("finds the newest wherever it sits in the page", func(t *testing.T) {
		newest := base.Add(3 * time.Minute)

		for name, page := range map[string][]database.Request{
			"first":  {at(3 * time.Minute), at(time.Minute), at(2 * time.Minute)},
			"last":   {at(time.Minute), at(2 * time.Minute), at(3 * time.Minute)},
			"middle": {at(time.Minute), at(3 * time.Minute), at(2 * time.Minute)},
		} {
			t.Run(name, func(t *testing.T) {
				assert.Equal(t, newest, newestCreatedAt(page))
			})
		}
	})

	t.Run("a single capture is its own newest", func(t *testing.T) {
		assert.Equal(t, base, newestCreatedAt([]database.Request{at(0)}))
	})
}

func TestHandleListRequests(t *testing.T) {
	t.Run("lists an endpoint's captures, newest first", func(t *testing.T) {
		id := endpointID(t)
		post(t, "/to/"+id, "older")
		post(t, "/to/"+id, "newer")

		captured := capturedRequests(t, id, "")

		require.Len(t, captured, 2)
		assert.Equal(t, "newer", captured[0].Body)
		assert.Equal(t, "older", captured[1].Body)
	})

	t.Run("the search parameter narrows the list", func(t *testing.T) {
		id := endpointID(t)
		post(t, "/to/"+id, "alpha")
		post(t, "/to/"+id, "beta")

		assert.Len(t, capturedRequests(t, id, "alpha"), 1)
		assert.Empty(t, capturedRequests(t, id, "no-such-term"))
	})

	// The listing is both filtered and windowed, so its length says nothing
	// about the endpoint. A control that clears the whole endpoint has to
	// report what it will actually delete.
	t.Run("the total is the endpoint's, not the filtered view's", func(t *testing.T) {
		id := endpointID(t)
		post(t, "/to/"+id, "alpha")
		post(t, "/to/"+id, "beta")

		assert.Equal(t, int64(2), listedTotal(t, id, ""))
		assert.Equal(t, int64(2), listedTotal(t, id, "alpha"))
		assert.Equal(t, int64(2), listedTotal(t, id, "no-such-term"))
	})

	t.Run("an endpoint with no traffic totals zero", func(t *testing.T) {
		assert.Equal(t, int64(0), listedTotal(t, endpointID(t), ""))
	})

	t.Run("an endpoint with no traffic lists nothing", func(t *testing.T) {
		assert.Empty(t, capturedRequests(t, endpointID(t), ""))
	})
}

// The cursor is what makes the listing pollable. Its promise is that echoing it
// back returns every capture exactly once, so these cover the round trip rather
// than the field's presence.
func TestHandleListRequestsCursor(t *testing.T) {
	t.Run("an endpoint with no traffic still carries a cursor", func(t *testing.T) {
		listing := listRequests(t, endpointID(t), "", "")

		assert.NotEmpty(t, listing.Cursor)
		assert.False(t, listing.HasMore)
	})

	// Without this the caller has nothing to advance from and would re-ask for
	// the same empty window forever.
	t.Run("the cursor from an empty endpoint is usable", func(t *testing.T) {
		id := endpointID(t)
		cursor := listRequests(t, id, "", "").Cursor

		post(t, "/to/"+id, "after")

		captured := listRequests(t, id, "", cursor).Requests
		require.Len(t, captured, 1)
		assert.Equal(t, "after", captured[0].Body)
	})

	t.Run("round-tripping the cursor returns only what is new", func(t *testing.T) {
		id := endpointID(t)
		post(t, "/to/"+id, "first")

		first := listRequests(t, id, "", "")
		require.Len(t, first.Requests, 1)

		post(t, "/to/"+id, "second")

		second := listRequests(t, id, "", first.Cursor)
		require.Len(t, second.Requests, 1)
		assert.Equal(t, "second", second.Requests[0].Body)
	})

	t.Run("a cursor with nothing behind it returns nothing but still advances", func(t *testing.T) {
		id := endpointID(t)
		post(t, "/to/"+id, "only")

		first := listRequests(t, id, "", "")
		second := listRequests(t, id, "", first.Cursor)

		assert.Empty(t, second.Requests)
		assert.NotEmpty(t, second.Cursor)
	})

	// A cursor that moved backwards would hand the caller captures it has
	// already processed, which is the one thing echoing it back promises not to
	// do. An empty page reports where the query ran, so a cursor ahead of that
	// has to survive the round trip unchanged.
	t.Run("a cursor is never handed back older than it was sent", func(t *testing.T) {
		ahead := time.Now().UTC().Add(time.Hour).Format(time.RFC3339Nano)

		listing := listRequests(t, endpointID(t), "", ahead)

		assert.Empty(t, listing.Requests)
		assert.Equal(t, ahead, listing.Cursor)
	})

	// total is what a delete-all will affect, so it stays endpoint-wide however
	// the listing is narrowed.
	t.Run("the total ignores the cursor", func(t *testing.T) {
		id := endpointID(t)
		post(t, "/to/"+id, "first")

		first := listRequests(t, id, "", "")

		assert.Equal(t, int64(1), listRequests(t, id, "", first.Cursor).Total)
	})

	// Ignoring an unparsable cursor would hand back the whole window, which a
	// caller cannot tell from a legitimate reply and would reprocess in full.
	t.Run("a malformed since is rejected rather than ignored", func(t *testing.T) {
		response := get(t, "/api/endpoints/"+endpointID(t)+"/requests?since=not-a-timestamp")

		assert.Equal(t, http.StatusBadRequest, response.StatusCode)
		assert.Contains(t, bodyOf(t, response), "RFC 3339")
	})

	t.Run("a plain RFC 3339 second-precision cursor is accepted", func(t *testing.T) {
		id := endpointID(t)
		post(t, "/to/"+id, "only")

		listing := listRequests(t, id, "", time.Now().UTC().Add(-time.Hour).Format(time.RFC3339))

		require.Len(t, listing.Requests, 1)
		assert.Equal(t, "only", listing.Requests[0].Body)
	})

	// hasMore is the signal a poller throttles on: it sleeps between calls
	// unless a page came back full, and a full page means the backlog is still
	// draining. Reporting it wrongly either stalls the drain or turns the poll
	// into a hot loop.
	t.Run("a full page reports more to come, and draining clears it", func(t *testing.T) {
		id := endpointID(t)
		for i := range requestPageSize + 1 {
			post(t, "/to/"+id, "burst-"+strconv.Itoa(i))
		}

		first := listRequests(t, id, "", "")
		require.Len(t, first.Requests, requestPageSize)
		assert.True(t, first.HasMore)

		second := listRequests(t, id, "", first.Cursor)
		assert.False(t, second.HasMore, "the tail of a burst is not a full page")
	})
}

// postCaptures stores n identical captures for a fresh endpoint and returns it.
func postCaptures(t *testing.T, n int, body string) string {
	t.Helper()
	id := endpointID(t)
	for range n {
		require.Equal(t, http.StatusOK, post(t, "/to/"+id, body).StatusCode)
	}
	return id
}

// drainCursor reads an endpoint whole the way a poller does, following the
// cursor until nothing more is promised, and returns how many it was handed.
func drainCursor(t *testing.T, id string) int {
	t.Helper()
	seen, cursor := 0, time.Unix(0, 0).UTC().Format(time.RFC3339Nano)
	for range 10 {
		page := listRequests(t, id, "", cursor)
		seen += len(page.Requests)
		cursor = page.Cursor
		if !page.HasMore {
			break
		}
	}
	return seen
}

func TestHandleListRequestsBudget(t *testing.T) {
	// A page counts rows, and a row escaped into JSON can be several times its
	// stored size. A page of large captures stops at the byte budget.
	largeBody := strings.Repeat("<", bodyLimit)

	t.Run("a page stops at the byte budget and reports more to come", func(t *testing.T) {
		listing := listRequests(t, postCaptures(t, 3, largeBody), "", "")

		assert.Len(t, listing.Requests, 1, "one escaped megabyte already fills the budget")
		assert.True(t, listing.HasMore)
		assert.Equal(t, int64(3), listing.Total)
	})

	// A capture larger than the budget is still handed over, or a cursored
	// poller would be stuck behind it forever.
	t.Run("a cursored poller drains captures larger than the budget", func(t *testing.T) {
		assert.Equal(t, 3, drainCursor(t, postCaptures(t, 3, largeBody)))
	})

	t.Run("small captures fill a page as before", func(t *testing.T) {
		listing := listRequests(t, postCaptures(t, 3, "small"), "", "")

		assert.Len(t, listing.Requests, 3)
		assert.False(t, listing.HasMore)
	})
}

// wholePage loads every capture a page could cover, bodies included, and only
// then cuts it. It is the plain reading of the listing's rules, too heavy to
// serve, that the served page has to match.
func wholePage(t *testing.T, id, search string, since time.Time) (page []database.Request, hasMore bool) {
	t.Helper()
	pattern := "%" + search + "%"
	query := database.DB.Limit(requestPageSize).
		Where("endpoint_id = ? AND (headers LIKE ? OR query_string LIKE ? OR body LIKE ?)",
			id, pattern, pattern, pattern)
	if since.IsZero() {
		query = query.Order("created_at DESC")
	} else {
		query = query.Where("created_at > ?", since).Order("created_at ASC")
	}
	var stored []database.Request
	require.NoError(t, query.Find(&stored).Error)
	page = withinBudget(stored)
	return page, len(stored) == requestPageSize || len(page) < len(stored)
}

// storeBodies stores one capture per body, one second apart from base.
func storeBodies(t *testing.T, base time.Time, bodies []string) string {
	t.Helper()
	id := endpointID(t)
	for i, body := range bodies {
		require.NoError(t, database.CreateRequest(t.Context(), &database.Request{
			UUID:       id + "-" + strconv.Itoa(i),
			EndpointID: id,
			Body:       body,
			Headers:    datatypes.JSON(`{"Host":"example.com"}`),
			CreatedAt:  base.Add(time.Duration(i) * time.Second),
		}))
	}
	return id
}

// repeatBody is a body of n bytes, or just under where unit does not divide it.
func repeatBody(unit string, n int) string {
	return strings.Repeat(unit, n/len(unit))
}

// mixedBodies is more than a page of bodies of every kind that JSON encodes
// differently, at varied sizes.
func mixedBodies() []string {
	// Fixed seed, so a failure repeats.
	random := rand.New(rand.NewPCG(1, 2))
	units := []string{"a", "<", "é", "\x00", "\xff", "\n", "\u2028", `"`}
	bodies := make([]string, requestPageSize+20)
	for i := range bodies {
		bodies[i] = repeatBody(units[i%len(units)], random.IntN(50<<10))
	}
	return bodies
}

// The database picks a page by stored size and the handler cuts it by encoded
// size. Whatever the bodies, the outcome has to be the page the encoded budget
// alone would give.
func TestHandleListRequestsMatchesTheWholePage(t *testing.T) {
	const mib = 1 << 20
	endpoints := map[string][]string{
		"nothing":                       {},
		"empty bodies past a full page": make([]string, requestPageSize+2),
		"exactly a full page":           make([]string, requestPageSize),
		"plain bodies around the budget": {
			repeatBody("a", mib), repeatBody("a", mib), repeatBody("a", mib), repeatBody("a", mib-2000),
			repeatBody("a", 100), repeatBody("a", mib),
		},
		"bodies that grow when encoded": {
			repeatBody("<", mib), "small", repeatBody("\x00", mib/2), repeatBody("\xff", mib/4), "small",
		},
		"mixed sizes and characters": mixedBodies(),
	}
	base := time.Date(2026, 8, 9, 12, 0, 0, 0, time.UTC)
	// No cursor, then one before, just after and well after the first capture.
	cursors := []time.Time{{}, base.Add(-time.Second), base.Add(time.Second), base.Add(90 * time.Second)}

	for name, bodies := range endpoints {
		t.Run(name, func(t *testing.T) {
			id := storeBodies(t, base, bodies)
			for _, since := range cursors {
				// Everything, some bodies, and every capture through its headers.
				for _, search := range []string{"", "aaaa", "example.com"} {
					assertServesWholePage(t, id, search, since)
				}
			}
		})
	}
}

func assertServesWholePage(t *testing.T, id, search string, since time.Time) {
	t.Helper()
	cursor := ""
	if !since.IsZero() {
		cursor = since.Format(time.RFC3339Nano)
	}
	page, hasMore := wholePage(t, id, search, since)
	// Through JSON, as the served page went, which replaces bytes that are not
	// UTF-8.
	encoded, err := json.Marshal(page)
	require.NoError(t, err)
	var want []database.Request
	require.NoError(t, json.Unmarshal(encoded, &want))

	listing := listRequests(t, id, search, cursor)

	assert.Equal(t, hasMore, listing.HasMore, "search %q since %q", search, cursor)
	// Not assert.Equal, which would print megabytes of bodies.
	assert.True(t, reflect.DeepEqual(want, listing.Requests), "search %q since %q", search, cursor)
}

func TestHandleListRequestsSearchLimit(t *testing.T) {
	search := func(t *testing.T, term string) *http.Response {
		t.Helper()
		return get(t, "/api/endpoints/"+endpointID(t)+"/requests?search="+url.QueryEscape(term))
	}

	t.Run("a term at the limit is searched, counted in characters", func(t *testing.T) {
		assert.Equal(t, http.StatusOK, search(t, strings.Repeat("é", searchLimit)).StatusCode)
	})

	t.Run("a longer term is refused with the limit", func(t *testing.T) {
		response := search(t, strings.Repeat("a", searchLimit+1))

		assert.Equal(t, http.StatusBadRequest, response.StatusCode)
		assert.JSONEq(t, `{"error":"search must be at most 128 characters"}`, bodyOf(t, response))
	})
}

func TestHandleListRequestsFailure(t *testing.T) {
	// An empty page with a fresh cursor would read as "nothing new", and a
	// poller would move past captures it was never handed.
	t.Run("a listing the store could not read answers 503", func(t *testing.T) {
		brokenStore(t)

		response := get(t, "/api/endpoints/"+endpointID(t)+"/requests")

		assert.Equal(t, http.StatusServiceUnavailable, response.StatusCode)
	})

	t.Run("a search that runs past the timeout is stopped and answers 503", func(t *testing.T) {
		captureLogs(t)
		// Many small bodies rather than a few large ones: the query stops between
		// captures, and under -race comparing one large body outlasts the timeout.
		id := storeBodies(t, time.Now(), slices.Repeat([]string{repeatBody("a", bodyLimit/16)}, 1280))
		term := strings.Repeat("a", searchLimit-1) + "b"
		start := time.Now()

		response, err := application(t).Test(
			httptest.NewRequest(http.MethodGet, "/api/endpoints/"+id+"/requests?search="+term, nil),
			fiber.TestConfig{Timeout: time.Minute})

		require.NoError(t, err)
		assert.Equal(t, http.StatusServiceUnavailable, response.StatusCode)
		assert.Less(t, time.Since(start), 3*listingTimeout, "the query has to stop, not only the answer")
	})
}

func TestHandleDeleteRequests(t *testing.T) {
	t.Run("deleting an endpoint's captures clears only that endpoint", func(t *testing.T) {
		id, other := endpointID(t), endpointID(t)+"-other"
		post(t, "/to/"+id, "x")
		post(t, "/to/"+other, "y")

		response := do(t, testRequest{
			method: http.MethodDelete,
			path:   "/api/endpoints/" + id + "/requests",
		})

		assert.Equal(t, http.StatusOK, response.StatusCode)
		assert.Empty(t, capturedRequests(t, id, ""))
		assert.Len(t, capturedRequests(t, other, ""), 1)
	})
}

func TestHandleDeleteRequest(t *testing.T) {
	t.Run("deleting one capture leaves the rest", func(t *testing.T) {
		id := endpointID(t)
		post(t, "/to/"+id, "keep")
		doomed := post(t, "/to/"+id, "delete")
		uuid := doomed.Header.Get(captureUUIDHeader)

		response := do(t, testRequest{
			method: http.MethodDelete,
			path:   "/api/endpoints/" + id + "/requests/" + uuid,
		})

		assert.Equal(t, http.StatusOK, response.StatusCode)
		captured := capturedRequests(t, id, "")
		require.Len(t, captured, 1)
		assert.Equal(t, "keep", captured[0].Body)
	})
}

// A viewer deletes captures to withdraw them, so a delete the store did not
// carry out must not be reported as done.
func TestHandleDeleteFailure(t *testing.T) {
	t.Run("deleting an endpoint's captures answers 503 when the store refuses", func(t *testing.T) {
		brokenStore(t)

		response := do(t, testRequest{method: http.MethodDelete, path: "/api/endpoints/" + endpointID(t) + "/requests"})

		assert.Equal(t, http.StatusServiceUnavailable, response.StatusCode)
	})

	t.Run("deleting one capture answers 503 when the store refuses", func(t *testing.T) {
		brokenStore(t)

		response := do(t, testRequest{method: http.MethodDelete, path: "/api/endpoints/" + endpointID(t) + "/requests/some-uuid"})

		assert.Equal(t, http.StatusServiceUnavailable, response.StatusCode)
	})
}
