package postgres_test

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"roindex/internal/store"
	"roindex/internal/store/postgres"
	"roindex/internal/store/storetest"
)

func TestConformance(t *testing.T) {
	dsn := os.Getenv("ROINDEX_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set ROINDEX_TEST_POSTGRES_DSN to run PostgreSQL conformance tests")
	}
	n := 0
	storetest.Run(t, func(t *testing.T) *store.Store {
		n++
		schema := fmt.Sprintf("roi_test_%d_%d", time.Now().UnixNano(), n)
		s, err := postgres.Open(context.Background(), dsn, schema)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		return s
	})
}
