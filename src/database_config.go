package main

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
)

const (
	// WAL lets the retention sweep and the listings read while captures are
	// written, and the busy timeout rides out the lock one writer takes rather
	// than failing the other. The driver reads only `_pragma` keys, so a
	// setting spelled any other way is silently ignored.
	databaseOptions = "_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)"
	databaseDSN     = "file:local.db?" + databaseOptions
)

func configuredDatabaseDSN(path string) (string, error) {
	if path == "" {
		return databaseDSN, nil
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("resolve DATABASE_PATH: %w", err)
	}
	if err := validateDatabasePath(absolute); err != nil {
		return "", err
	}
	// A filename may contain URI delimiters without changing SQLite's options.
	connection := url.URL{Scheme: "file", Path: filepath.ToSlash(absolute), RawQuery: databaseOptions}
	return connection.String(), nil
}

func validateDatabasePath(path string) error {
	if err := validateDatabaseDirectory(filepath.Dir(path)); err != nil {
		return err
	}
	return validateDatabaseFile(path)
}

func validateDatabaseFile(path string) error {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read DATABASE_PATH: %w", err)
	}
	if !info.Mode().IsRegular() {
		return errors.New("DATABASE_PATH must name a regular file")
	}
	return nil
}

func validateDatabaseDirectory(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("read DATABASE_PATH parent directory: %w", err)
	}
	if !info.IsDir() {
		return errors.New("DATABASE_PATH parent must be a directory")
	}
	return nil
}
