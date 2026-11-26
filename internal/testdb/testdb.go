// Package testdb gives tests the database URL from VISION_TEST_DATABASE_URL,
// and refuses to run against a database whose name does not contain "test".
// Several tests claim or delete rows broadly (the crawler test drains the
// whole frontier), so pointing them at a working database destroys real data.
package testdb

import (
	"net/url"
	"os"
	"strings"
	"testing"
)

// URL returns the test database URL, skipping the test when it is unset and
// failing it when the database name lacks "test".
func URL(t testing.TB) string {
	t.Helper()
	dsn := os.Getenv("VISION_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("VISION_TEST_DATABASE_URL not set")
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("VISION_TEST_DATABASE_URL: %v", err)
	}
	if name := strings.TrimPrefix(u.Path, "/"); !strings.Contains(strings.ToLower(name), "test") {
		t.Fatalf("refusing to run database tests against %q: use a dedicated database whose name contains \"test\"", name)
	}
	return dsn
}
