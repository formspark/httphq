package main

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRenderSecurityTxt(t *testing.T) {
	t.Run("keeps the contact file current", func(t *testing.T) {
		expires, err := time.Parse(time.RFC3339, securityTxtExpires)
		require.NoError(t, err)
		assert.True(t, expires.After(time.Now()), "security.txt has expired")
	})

	t.Run("is served as plain text", func(t *testing.T) {
		response := get(t, "/.well-known/security.txt")

		assert.Equal(t, http.StatusOK, response.StatusCode)
		assert.Equal(t, "text/plain; charset=utf-8", response.Header.Get("Content-Type"))
	})

	// The canonical URL comes from the request, so a self-hosted deployment
	// never claims another deployment's address.
	t.Run("states the contact and this deployment's canonical URL", func(t *testing.T) {
		body := bodyOf(t, get(t, "/.well-known/security.txt"))

		assert.Equal(t, "Contact: mailto:bjorn@bjornkrols.com\n"+
			"Expires: 2027-11-28T00:00:00.000Z\n"+
			"Preferred-Languages: en\n"+
			"Canonical: http://example.com/.well-known/security.txt\n", body)
	})
}
