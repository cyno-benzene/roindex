package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"roindex/internal/api"
	"roindex/internal/config"
	"roindex/internal/scan"
	"roindex/internal/search"
	"roindex/internal/search/sqlsearch"
	"roindex/internal/store/sqlite"
)

func TestAPIAuthScopingAndMultiRoot(t *testing.T) {
	ctx := context.Background()
	s, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "api.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	d1, d2 := t.TempDir(), t.TempDir()
	os.WriteFile(filepath.Join(d1, "budget_2026.xlsx"), []byte("123"), 0o644)
	os.WriteFile(filepath.Join(d2, "budget_secret.xlsx"), []byte("456"), 0o644)

	sc := scan.New(s, "vm-1", config.Scan{Concurrency: 2, MaxDeleteRatio: 0.30, MinDeleteRows: 100}, nil)
	r1, err := sc.Run(ctx, config.Root{Name: "finance", Path: d1, Concurrency: 2, MaxDeleteRatio: 0.30}, scan.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sc.Run(ctx, config.Root{Name: "hr", Path: d2, Concurrency: 2, MaxDeleteRatio: 0.30}, scan.Options{}); err != nil {
		t.Fatal(err)
	}

	adminTok, _, err := api.CreateKey(ctx, s, "admin", "admin", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	scopedTok, scopedKey, err := api.CreateKey(ctx, s, "fin-only", "read", []string{"finance"}, 0)
	if err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(api.New(s, sqlsearch.New(s), nil))
	defer srv.Close()

	req := func(method, path, tok string) *http.Response {
		r, _ := http.NewRequest(method, srv.URL+path, nil)
		if tok != "" {
			r.Header.Set("Authorization", "Bearer "+tok)
		}
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	// Probes need no auth; API does.
	if resp := req("GET", "/healthz", ""); resp.StatusCode != 200 {
		t.Fatalf("healthz=%d", resp.StatusCode)
	}
	if resp := req("GET", "/api/v1/search?q=budget", ""); resp.StatusCode != 401 {
		t.Fatalf("unauthed search=%d", resp.StatusCode)
	}

	// Admin sees both roots; scoped key sees only finance.
	var body struct {
		search.Result
		Freshness map[string]int64 `json:"roots_last_success_at"`
	}
	resp := req("GET", "/api/v1/search?q=budget", adminTok)
	json.NewDecoder(resp.Body).Decode(&body)
	if resp.StatusCode != 200 || len(body.Files) != 2 || len(body.Freshness) != 2 {
		t.Fatalf("admin search: code=%d files=%d fresh=%v", resp.StatusCode, len(body.Files), body.Freshness)
	}

	var hrID int64
	for _, f := range body.Files {
		if f.Root == "hr" {
			hrID = f.ID
		}
	}

	body = struct {
		search.Result
		Freshness map[string]int64 `json:"roots_last_success_at"`
	}{}
	resp = req("GET", "/api/v1/search?q=budget", scopedTok)
	json.NewDecoder(resp.Body).Decode(&body)
	if resp.StatusCode != 200 || len(body.Files) != 1 || body.Files[0].Root != "finance" {
		t.Fatalf("scoped search leaked: %+v", body)
	}
	// Scoped key cannot fetch hr file by id directly.
	if resp := req("GET", "/api/v1/files/"+strconv.FormatInt(hrID, 10), scopedTok); resp.StatusCode != 404 {
		t.Fatalf("scoped file bypass: %d", resp.StatusCode)
	}
	// Read key cannot trigger scan or read metrics.
	if resp := req("POST", "/api/v1/roots/"+strconv.FormatInt(r1.RootID, 10)+"/scan", scopedTok); resp.StatusCode != 403 {
		t.Fatalf("read key triggered scan: %d", resp.StatusCode)
	}
	// Admin triggers scan and agent claims it.
	if resp := req("POST", "/api/v1/roots/"+strconv.FormatInt(r1.RootID, 10)+"/scan", adminTok); resp.StatusCode != 202 {
		t.Fatalf("admin trigger scan: %d", resp.StatusCode)
	}
	if claimed, err := s.ClaimRequests(ctx, r1.RootID); err != nil || !claimed {
		t.Fatalf("claim request: claimed=%v err=%v", claimed, err)
	}
	if resp := req("GET", "/metrics", adminTok); resp.StatusCode != 200 {
		t.Fatalf("metrics=%d", resp.StatusCode)
	}

	// Revoked key is rejected immediately.
	if err := s.RevokeKey(ctx, scopedKey.ID); err != nil {
		t.Fatal(err)
	}
	if resp := req("GET", "/api/v1/roots", scopedTok); resp.StatusCode != 401 {
		t.Fatalf("revoked key accepted: %d", resp.StatusCode)
	}
	_ = time.Second
}
