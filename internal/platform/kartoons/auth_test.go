package kartoons

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

type memoryStore struct {
	mu      sync.Mutex
	rec     Record
	saved   int
	ensured int
}

func (s *memoryStore) Load(context.Context) (Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rec, nil
}

func (s *memoryStore) Save(_ context.Context, snap Snapshot) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rec.Access = snap.AccessToken
	s.rec.Refresh = snap.RefreshToken
	s.rec.Stremio = snap.StremioToken
	s.saved++
	return nil
}

func (s *memoryStore) ClearForce(context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rec.ForceRefresh = false
	return nil
}

func (s *memoryStore) Ensure(context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensured++
	return nil
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestExtractStremioToken(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"empty", "   ", ""},
		{"raw", "  _IZEwoeqSz3BorfYE6feI-EgD91AXqX1nNw7Sn2rkDw  ", "_IZEwoeqSz3BorfYE6feI-EgD91AXqX1nNw7Sn2rkDw"},
		{"https manifest url", "https://api.kartoons.to/api/stremio/manifest.json?token=_IZEwoeqSz3BorfYE6feI-EgD91AXqX1nNw7Sn2rkDw", "_IZEwoeqSz3BorfYE6feI-EgD91AXqX1nNw7Sn2rkDw"},
		{"stremio scheme url", "stremio://api.kartoons.me/api/stremio/manifest.json?token=abc_123-XYZ", "abc_123-XYZ"},
		{"bare query", "token=abc_123", "abc_123"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ExtractStremioToken(tc.in); got != tc.want {
				t.Fatalf("ExtractStremioToken(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestUseStore_SeedsMissingStremioTokenAndRespectsExistingDB(t *testing.T) {
	store := &memoryStore{
		rec: Record{
			Access:  "bearer-access",
			Refresh: "bearer-refresh",
		},
	}
	m := &Manager{
		stremio:       DefaultStremioToken,
		stremioSource: "default",
		http:          &http.Client{},
		logger:        discardLogger(),
	}

	m.UseStore(context.Background(), store, discardLogger())

	tok, src := m.StremioToken()
	if tok != DefaultStremioToken || src != "db" {
		t.Fatalf("got StremioToken() = (%q, %q), want (%q, %q)", tok, src, DefaultStremioToken, "db")
	}
	if store.saved != 1 || store.rec.Stremio != DefaultStremioToken {
		t.Fatalf("expected missing stremio_token to be persisted to store (saved=%d, rec.Stremio=%q)", store.saved, store.rec.Stremio)
	}
	if store.rec.Access != "bearer-access" || store.rec.Refresh != "bearer-refresh" {
		t.Fatalf("expected existing bearer tokens to remain intact, got (%q, %q)", store.rec.Access, store.rec.Refresh)
	}

	// Next boot: custom DB token overrides default.
	store.rec.Stremio = "db-custom-stremio"
	m2 := &Manager{
		stremio:       DefaultStremioToken,
		stremioSource: "default",
		http:          &http.Client{},
		logger:        discardLogger(),
	}
	m2.UseStore(context.Background(), store, discardLogger())
	if tok2, src2 := m2.StremioToken(); tok2 != "db-custom-stremio" || src2 != "db" {
		t.Fatalf("expected DB token to take precedence, got (%q, %q)", tok2, src2)
	}
}

func TestDo_SkipsBearerAndRefreshOnStremioPaths(t *testing.T) {
	refreshCalled := false
	refreshSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		refreshCalled = true
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer refreshSrv.Close()

	var gotAuth string
	m := &Manager{
		access:     "header.eyJleHAiOjQxMDI0NDQ4MDB9.sig", // 2100-01-01
		refresh:    "refresh-tok",
		stremio:    DefaultStremioToken,
		refreshURL: refreshSrv.URL,
		http:       refreshSrv.Client(),
		logger:     discardLogger(),
	}

	stremioSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer stremioSrv.Close()

	// Wrap request with Host api.kartoons.to while targeting the test listener via RoundTripper.
	req, _ := http.NewRequest(http.MethodGet, stremioSrv.URL+"/api/stremio/manifest.json?token=bad", nil)
	req.Host = "api.kartoons.to"
	req.URL.Host = "api.kartoons.to"
	req.URL.Scheme = "http"

	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			clone := r.Clone(r.Context())
			clone.URL.Host = stremioSrv.Listener.Addr().String()
			clone.URL.Scheme = "http"
			return http.DefaultTransport.RoundTrip(clone)
		}),
	}

	resp, err := m.Do(client, req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	resp.Body.Close()

	if gotAuth != "" {
		t.Fatalf("expected no Authorization header on /api/stremio request, got %q", gotAuth)
	}
	if refreshCalled || m.Status().LastError != "" {
		t.Fatalf("expected no bearer refresh or lastError on stremio 401, refreshCalled=%v lastError=%q", refreshCalled, m.Status().LastError)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}
