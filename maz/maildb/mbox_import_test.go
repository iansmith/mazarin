package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v4"
)

func importForTest(t *testing.T, path string) (*badger.DB, int, error) {
	t.Helper()
	SetImportBadgerDir(filepath.Join(t.TempDir(), "badger"))
	messages := 0
	tracker := &ftiTracker{queue: make(chan ftiQueueItem, 256)}
	db, err := mailImport(path, tracker, func(*badger.DB) {}, func(string, time.Time) { messages++ })
	if db != nil {
		t.Cleanup(func() { db.Close() })
	}
	return db, messages, err
}

// A missing mailbox is an empty one. It used to be an error without a
// database, and then maildb never became ready.
func TestMailImportMissingMailboxIsEmpty(t *testing.T) {
	db, n, err := importForTest(t, filepath.Join(t.TempDir(), "current.mbox"))
	if err != nil || db == nil {
		t.Fatalf("mailImport = db %v, err %v; want an empty database and no error", db != nil, err)
	}
	if n != 0 {
		t.Fatalf("messages = %d, want 0", n)
	}
}

// An import that fails still returns the database, so that maildb becomes ready
// with what there is.
func TestMailImportErrorKeepsTheDatabase(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	db, _, err := importForTest(t, filepath.Join(file, "current.mbox")) // ENOTDIR
	if err == nil || db == nil {
		t.Fatalf("mailImport = db %v, err %v; want a database and an error", db != nil, err)
	}
}

func TestMailImportReadsMbox(t *testing.T) {
	path := filepath.Join(t.TempDir(), "current.mbox")
	mbox := "From a@example.com Mon Jan  5 10:00:00 2026\n" +
		"Message-ID: <1@example.com>\nFrom: a@example.com\nSubject: one\n" +
		"Date: Mon, 5 Jan 2026 10:00:00 +0000\n\nhello\n"
	if err := os.WriteFile(path, []byte(mbox), 0o600); err != nil {
		t.Fatal(err)
	}
	db, n, err := importForTest(t, path)
	if err != nil || db == nil || n != 1 {
		t.Fatalf("mailImport = db %v, %d messages, err %v; want a database with 1", db != nil, n, err)
	}
}
