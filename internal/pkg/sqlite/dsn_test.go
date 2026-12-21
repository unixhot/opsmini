package sqlite

import (
	"path/filepath"
	"strings"
	"testing"

	"gorm.io/gorm"
)

func TestWithBusyTimeout(t *testing.T) {
	cases := []struct{ in, want string }{
		{":memory:", ":memory:?_busy_timeout=10000"},
		{`C:\data\opsmini.db`, `C:\data\opsmini.db?_busy_timeout=10000`},
		{"file:x.db?mode=memory&cache=shared", "file:x.db?mode=memory&cache=shared&_busy_timeout=10000"},
		{"x.db?_busy_timeout=5000", "x.db?_busy_timeout=5000"},
		{"x.db?_timeout=3000", "x.db?_timeout=3000"},
		{"x.db?_pragma=busy_timeout(3000)", "x.db?_pragma=busy_timeout(3000)"},
	}
	for _, c := range cases {
		if got := withBusyTimeout(c.in); got != c.want {
			t.Errorf("withBusyTimeout(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestOpenAppliesBusyTimeout(t *testing.T) {
	path := filepath.Join(t.TempDir(), "busy.db")
	db, err := gorm.Open(Open(path), &gorm.Config{})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	var got int
	if err := db.Raw("PRAGMA busy_timeout").Scan(&got).Error; err != nil {
		t.Fatalf("pragma busy_timeout: %v", err)
	}
	if got != defaultBusyTimeoutMS {
		t.Fatalf("busy_timeout = %d, want %d", got, defaultBusyTimeoutMS)
	}
	// A second connection to the same file must not see the path mangled by
	// the query string.
	var name string
	if err := db.Raw("PRAGMA database_list").Row().Scan(new(int), new(string), &name); err != nil {
		t.Fatalf("database_list: %v", err)
	}
	if !strings.HasSuffix(name, "busy.db") {
		t.Fatalf("database path = %q, want suffix busy.db", name)
	}
}
