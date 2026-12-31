package sqlite_test

import (
	"context"
	"path/filepath"
	"testing"

	"roindex/internal/store"
	"roindex/internal/store/sqlite"
	"roindex/internal/store/storetest"
)

func TestConformance(t *testing.T) {
	storetest.Run(t, func(t *testing.T) *store.Store {
		s, err := sqlite.Open(context.Background(), filepath.Join(t.TempDir(), "test.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		return s
	})
}
