package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestDiscoveryCredentialsRequireCoreAcceptance(t *testing.T) {
	coreServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/internal/stats" {
			t.Errorf("unexpected validation request: %s %s", r.Method, r.URL.Path)
		}
		if got := r.URL.Query().Get("service"); got != "__verify__" {
			t.Errorf("verification service filter = %q", got)
		}
		if r.Header.Get("X-Panel-Module") == "metrics" && r.Header.Get("X-Panel-Token") == "current" {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(coreServer.Close)
	oldCore := core
	core = coreServer.URL
	t.Cleanup(func() { core = oldCore })

	if !verifiedCredentials([2]string{"metrics", "current"}) {
		t.Fatal("accepted credentials were rejected")
	}
	if verifiedCredentials([2]string{"metrics", "expired"}) {
		t.Fatal("rejected credentials were accepted")
	}
}

func TestRejectedSampleRevokesOnlyTheTokenUsed(t *testing.T) {
	oldCore, oldCreds := core, creds.Load()
	t.Cleanup(func() { core = oldCore; creds.Store(oldCreds) })
	for _, rotate := range []bool{false, true} {
		creds.Store(&[2]string{moduleName, "old"})
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if rotate {
				creds.Store(&[2]string{moduleName, "new"})
			}
			http.Error(w, "sensitive details", http.StatusUnauthorized)
		}))
		core = server.URL
		_, _, err := fetchStats(t.Context())
		server.Close()
		if err == nil || strings.Contains(err.Error(), "sensitive details") {
			t.Errorf("unexpected sampling error: %v", err)
		}
		got := creds.Load()
		if (rotate && (got == nil || got[1] != "new")) || (!rotate && got != nil) {
			t.Errorf("wrong credentials retained after rejection, rotation = %t", rotate)
		}
	}
}

func TestPagesRequireVerifiedCredentials(t *testing.T) {
	db, _ := seeded(t)
	mux := handler(db, new(serviceHistory))
	old := creds.Swap(nil)
	t.Cleanup(func() { creds.Store(old) })
	get := func(path, name, token string, want int) {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.Header.Set("X-Panel-Module", name)
		r.Header.Set("X-Panel-Token", token)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != want {
			t.Errorf("%s returned %d, want %d", path, w.Code, want)
		}
	}
	get("/health", "", "", http.StatusOK)
	get("/manifest", "", "", http.StatusOK)
	get("/", moduleName, "current", http.StatusUnauthorized)
	creds.Store(&[2]string{moduleName, "current"})
	for _, path := range []string{"/", "/service?service=api"} {
		get(path, "", "", http.StatusUnauthorized)
		get(path, moduleName, "invalid", http.StatusUnauthorized)
		get(path, "other", "current", http.StatusUnauthorized)
		get(path, moduleName, "current", http.StatusOK)
	}

	finish := make(chan struct{})
	coreServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		<-finish
		w.WriteHeader(http.StatusOK)
	}))
	defer coreServer.Close()
	oldCore := core
	core = coreServer.URL
	t.Cleanup(func() { core = oldCore })
	get("/manifest", moduleName, "rotated", http.StatusOK)
	check := checkingCredentials.Load()
	close(finish)
	if check == nil {
		t.Fatal("expected asynchronous verification")
	}
	select {
	case <-check.done:
	case <-time.After(5 * time.Second):
		t.Fatal("verification timed out")
	}
	get("/", moduleName, "current", http.StatusUnauthorized)
	get("/", moduleName, "rotated", http.StatusOK)
}
