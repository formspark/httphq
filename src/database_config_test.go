package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// openStore opens the SQLite store a DSN names and closes it when the test ends.
func openStore(t *testing.T, dsn string) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = pool.Close() })
	return db
}

// assertStoreSettings asks the open store for the pragmas databaseOptions
// names. The driver ignores anything that is not a `_pragma` key, so a DSN is
// only proven by the store it opens.
func assertStoreSettings(t *testing.T, db *gorm.DB) {
	t.Helper()
	var journalMode string
	var busyTimeout, synchronous int
	require.NoError(t, db.Raw("PRAGMA journal_mode").Scan(&journalMode).Error)
	require.NoError(t, db.Raw("PRAGMA busy_timeout").Scan(&busyTimeout).Error)
	require.NoError(t, db.Raw("PRAGMA synchronous").Scan(&synchronous).Error)

	assert.Equal(t, "wal", journalMode, "readers must not block capture writes")
	assert.Equal(t, 5000, busyTimeout)
	assert.Equal(t, 1, synchronous, "NORMAL")
}

func TestDatabaseDSN(t *testing.T) {
	t.Run("opens the store with the settings it names", func(t *testing.T) {
		dsn := strings.Replace(databaseDSN, "local.db", filepath.Join(t.TempDir(), "local.db"), 1)
		assertStoreSettings(t, openStore(t, dsn))
	})
}

func TestConfiguredDatabaseDSN(t *testing.T) {
	t.Run("keeps the existing default when unset", func(t *testing.T) {
		dsn, err := configuredDatabaseDSN("")
		require.NoError(t, err)
		assert.Equal(t, databaseDSN, dsn)
	})

	t.Run("opens a custom file without interpreting filename delimiters as options", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "capture ?mode=memory#%.db")
		dsn, err := configuredDatabaseDSN(path)
		require.NoError(t, err)
		db := openStore(t, dsn)
		require.NoError(t, db.Exec("CREATE TABLE captures (body TEXT)").Error)
		require.NoError(t, db.Exec("INSERT INTO captures VALUES ('hello')").Error)
		var body string
		require.NoError(t, db.Raw("SELECT body FROM captures").Scan(&body).Error)
		assert.Equal(t, "hello", body)
		for _, suffix := range []string{"", "-wal", "-shm"} {
			_, err := os.Stat(path + suffix)
			assert.NoError(t, err)
		}
	})

	t.Run("opens a custom file with the default store settings", func(t *testing.T) {
		dsn, err := configuredDatabaseDSN(filepath.Join(t.TempDir(), "captures.db"))
		require.NoError(t, err)
		assertStoreSettings(t, openStore(t, dsn))
	})

	t.Run("accepts an existing database file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "captures.db")
		require.NoError(t, os.WriteFile(path, nil, 0600))
		_, err := configuredDatabaseDSN(path)
		assert.NoError(t, err)
	})

	t.Run("resolves a relative file inside the working directory", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)
		dsn, err := configuredDatabaseDSN("captures.db")
		require.NoError(t, err)
		openStore(t, dsn)
		_, err = os.Stat(filepath.Join(dir, "captures.db"))
		assert.NoError(t, err)
	})

	t.Run("refuses a relative path when the working directory no longer exists", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)
		require.NoError(t, os.Remove(dir))
		_, err := configuredDatabaseDSN("captures.db")
		assert.ErrorContains(t, err, "resolve DATABASE_PATH")
	})

	t.Run("refuses an invalid filename", func(t *testing.T) {
		_, err := configuredDatabaseDSN(filepath.Join(t.TempDir(), "capture\x00.db"))
		assert.ErrorContains(t, err, "read DATABASE_PATH")
	})

	t.Run("refuses a directory as the database file", func(t *testing.T) {
		_, err := configuredDatabaseDSN(t.TempDir())
		assert.ErrorContains(t, err, "must name a regular file")
	})

	t.Run("refuses a missing parent directory", func(t *testing.T) {
		_, err := configuredDatabaseDSN(filepath.Join(t.TempDir(), "missing", "captures.db"))
		assert.ErrorContains(t, err, "parent directory")
	})

	t.Run("refuses a regular file as the parent directory", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "parent")
		require.NoError(t, os.WriteFile(path, nil, 0600))
		_, err := configuredDatabaseDSN(filepath.Join(path, "captures.db"))
		assert.ErrorContains(t, err, "parent must be a directory")
	})
}
