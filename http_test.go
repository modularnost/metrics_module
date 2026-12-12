package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

func TestFetchStatsRejectsOversizeResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// A complete JSON array at the start must not hide an oversized body.
		if _, err := io.WriteString(w, "[]"+strings.Repeat(" ", maxStatsResponse)); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(server.Close)
	oldCore := core
	oldCreds := creds.Swap(&[2]string{"metrics", "token"})
	core = server.URL
	t.Cleanup(func() { core = oldCore; creds.Store(oldCreds) })

	stats, _, err := fetchStats(t.Context())
	if stats != nil || err == nil || !strings.Contains(err.Error(), "stats response exceeds") {
		t.Fatalf("fetchStats returned %v, %v", stats, err)
	}
}

func TestFetchStatsUsesPageInterestWhenAvailable(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page_interest") != "1" {
			t.Error("stats request did not ask for page interest")
		}
		w.Header().Set("X-Panel-Watched-Pages", "path=%2Fservice")
		_, _ = io.WriteString(w, "[]")
	}))
	t.Cleanup(server.Close)
	oldCore := core
	oldCreds := creds.Swap(&[2]string{"metrics", "token"})
	core = server.URL
	t.Cleanup(func() { core = oldCore; creds.Store(oldCreds) })
	_, hint, err := fetchStats(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		hint string
		want []string
	}{
		{hint, []string{"/service"}},
		{"none", nil},
		{"", []string{"/", "/service"}},
		{"path=%zz", []string{"/", "/service"}},
		{"path=%2F&path=%2F", []string{"/"}},
	} {
		if got := notificationPages(tt.hint); !slices.Equal(got, tt.want) {
			t.Errorf("hint %q: got %v, want %v", tt.hint, got, tt.want)
		}
	}
}

func TestSampleNotifiesOnlyWatchedPages(t *testing.T) {
	db, _ := seeded(t)
	oldCore := core
	oldCreds := creds.Swap(&[2]string{moduleName, "token"})
	t.Cleanup(func() { core = oldCore; creds.Store(oldCreds) })
	both := []string{"/", "/service"}
	for _, tc := range []struct {
		hint string
		want []string
	}{
		{"none", nil},
		{"path=%2Fservice", []string{"/service"}},
		{"path=%2F&path=%2F", []string{"/"}},
		{"path=%2F&path=%2Fservice", both},
		{"", both},
		{"path=%2F&path=%xx", both},
		{"path=%2Funknown", both},
		{"other=none", both},
	} {
		var got []string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/internal/stats":
				if r.URL.Query().Get("page_interest") != "1" {
					t.Error("did not request page interest")
				}
				if tc.hint != "" {
					w.Header().Set("X-Panel-Watched-Pages", tc.hint)
				}
				io.WriteString(w, `[{"service":"db","cpu":12}]`)
			case "/internal/ui/changed":
				var event struct{ Path string }
				if err := json.NewDecoder(r.Body).Decode(&event); err != nil {
					t.Error(err)
				}
				got = append(got, event.Path)
				w.WriteHeader(http.StatusNoContent)
			default:
				t.Errorf("unexpected request to %s", r.URL.Path)
			}
		}))
		core = server.URL
		err := sample(t.Context(), db, new(serviceHistory))
		server.Close()
		if err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("hint %q: notified %v, want %v, err %v", tc.hint, got, tc.want, err)
		}
		var cpu float64
		if err := db.QueryRow(`SELECT cpu FROM samples WHERE service='db'`).Scan(&cpu); err != nil || cpu != 12 {
			t.Fatalf("sample missing: %v, %v", cpu, err)
		}
	}
}

func TestReadStatsAggregatesOneCompleteArray(t *testing.T) {
	stats, err := readStats(strings.NewReader(`[{"service":"api","mem":10},{"service":"api","mem":20},{"err":"offline"}]`))
	if err != nil || len(stats) != 1 || stats["api"].mem != 30 || stats["api"].count != 2 {
		t.Fatalf("readStats: %v, %v", stats, err)
	}
	for _, raw := range []string{"[]", "null"} {
		if stats, err := readStats(strings.NewReader(raw)); err != nil || len(stats) != 0 {
			t.Errorf("empty cluster: %v, %v", stats, err)
		}
	}
	for _, raw := range []string{"", "{}", "[] []", "null []", "[{}", "[}", `[{"service":"api"},`} {
		if stats, err := readStats(strings.NewReader(raw)); err == nil || stats != nil {
			t.Errorf("accepted partial or invalid data %q", raw)
		}
	}
}

func TestCoreRequestsRejectRedirects(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("followed redirect with module credentials")
	}))
	defer target.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	oldCore := core
	oldCreds := creds.Swap(&[2]string{moduleName, "token"})
	core = server.URL
	t.Cleanup(func() { core = oldCore; creds.Store(oldCreds) })
	if _, _, err := fetchStats(t.Context()); err == nil {
		t.Error("fetchStats accepted redirect")
	}
	if err := changed(t.Context(), "/"); err == nil {
		t.Error("changed accepted redirect")
	}
	if verifiedCredentials(*creds.Load()) {
		t.Error("verification accepted redirect")
	}
}
