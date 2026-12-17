package main

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func TestHealthzTouchesDatabase(t *testing.T) {
	if err := initStore(filepath.Join(t.TempDir(), "h.db")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pdb.Close() })
	health.at = health.at.AddDate(-1, 0, 0)
	w := httptest.NewRecorder()
	healthHandler(w, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"ok":true`) {
		t.Fatalf("healthy store: %d %s", w.Code, w.Body)
	}
	pdb.Close() // the database goes away
	health.at = health.at.AddDate(-1, 0, 0)
	w = httptest.NewRecorder()
	healthHandler(w, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if w.Code != http.StatusServiceUnavailable || strings.Contains(w.Body.String(), "sql") {
		t.Fatalf("down store must be 503 without details: %d %s", w.Code, w.Body)
	}
}
