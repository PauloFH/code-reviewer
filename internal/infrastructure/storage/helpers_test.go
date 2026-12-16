package storage

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"net/url"
	"os"
	"testing"
)

// testEncKey is base64 of "0123456789abcdef0123456789abcdef" (32 bytes).
const testEncKey = "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY="

// testDatabaseURL is the Postgres the tests use (TEST_DATABASE_URL). Without
// it the tests skip locally; in CI (CI set) they fail instead of passing empty.
func testDatabaseURL(t *testing.T) string {
	t.Helper()
	u := os.Getenv("TEST_DATABASE_URL")
	if u == "" {
		if os.Getenv("CI") != "" {
			t.Fatal("TEST_DATABASE_URL is required in CI")
		}
		t.Skip("TEST_DATABASE_URL not set; see CLAUDE.md, Testes")
	}
	return u
}

// newTestSchemaURL creates an empty schema, dropped when the test ends, and
// returns a TEST_DATABASE_URL whose connections use it: tests never share tables.
func newTestSchemaURL(t *testing.T) string {
	t.Helper()
	base := testDatabaseURL(t)
	admin, err := sql.Open("pgx", base)
	if err != nil {
		t.Fatalf("connecting to TEST_DATABASE_URL: %v", err)
	}
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	schema := "t_" + hex.EncodeToString(b)
	if _, err := admin.Exec(`CREATE SCHEMA ` + schema); err != nil {
		admin.Close()
		t.Fatalf("creating test schema: %v", err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(`DROP SCHEMA ` + schema + ` CASCADE`)
		admin.Close()
	})
	u, err := url.Parse(base)
	if err != nil {
		t.Fatalf("TEST_DATABASE_URL must be a postgres:// URL: %v", err)
	}
	q := u.Query()
	q.Set("search_path", schema) // pgx sends unknown parameters as session settings
	u.RawQuery = q.Encode()
	return u.String()
}

func openAt(t *testing.T, databaseURL, key string) (*Repository, error) {
	t.Helper()
	repo, err := Open(databaseURL, key)
	if err == nil {
		t.Cleanup(func() { _ = repo.Close() })
	}
	return repo, err
}

func newTestRepoAt(t *testing.T, databaseURL string) *Repository {
	t.Helper()
	repo, err := openAt(t, databaseURL, testEncKey)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return repo
}

func newTestRepo(t *testing.T) *Repository {
	t.Helper()
	return newTestRepoAt(t, newTestSchemaURL(t))
}
