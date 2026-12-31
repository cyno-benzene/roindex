package web_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"roindex/internal/api"
	"roindex/internal/search/sqlsearch"
	"roindex/internal/store/sqlite"
	"roindex/internal/web"
)

func TestWebUIServesPageAndEnforcesAPIAuth(t *testing.T) {
	ctx := context.Background()
	s, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "web.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	tok, _, err := api.CreateKey(ctx, s, "ui", "read", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(web.New(api.New(s, sqlsearch.New(s), nil)))
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(resp.Header.Get("Content-Type"), "text/html") || !strings.Contains(string(body), "value=\"name\" selected") {
		t.Fatalf("unexpected UI response: code=%d ct=%q (expected filename-only default scope)", resp.StatusCode, resp.Header.Get("Content-Type"))
	}

	resp, err = http.Get(srv.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("healthz=%d", resp.StatusCode)
	}

	// API proxy must still enforce Bearer auth.
	resp, err = http.Get(srv.URL + "/api/v1/search?q=test")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("unauthenticated /api/v1/search=%d, want 401", resp.StatusCode)
	}

	req, _ := http.NewRequest("GET", srv.URL+"/api/v1/search?q=test", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("authenticated /api/v1/search=%d, want 200", resp.StatusCode)
	}
}
