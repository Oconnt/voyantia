package gateway

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"voyantia/state"
)

type identityTransport func(*http.Request) (*http.Response, error)

func (f identityTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestOAuthRoutes(t *testing.T) {
	store, err := state.Open(t.Context(), "memory", "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	cfg := Config{OAuth: OAuthConfig{Endpoint: "https://id.example/introspect", ClientID: "gateway", ClientSecret: "secret", Audience: "voyantia"}}
	h := NewGateway(store, cfg, testLogger())
	previous := identityClient
	t.Cleanup(func() { identityClient = previous })
	var claims string
	identityClient = &http.Client{Transport: identityTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method != "POST" || r.FormValue("token") != "test.jwt.token" {
			return nil, fmt.Errorf("invalid introspection request")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(claims))}, nil
	})}
	for _, tc := range []struct {
		claims string
		want   int
	}{
		{`{"active":true,"scope":"incidents:read","aud":["voyantia"]}`, 200},
		{`{"active":true,"scope":"incidents:read","aud":"different"}`, 401},
		{`{"active":true,"scope":"incidents:retry","aud":"voyantia"}`, 401},
		{`{"active":false,"scope":"incidents:read","aud":"voyantia"}`, 401},
		{`{"active":true,"scope":"incidents:read","aud":"voyantia","exp":1}`, 401},
	} {
		claims = tc.claims
		w := request(h, "GET", "/v1/incidents", "test.jwt.token", nil)
		if w.Code != tc.want {
			t.Fatalf("claims %s: got %d, want %d", claims, w.Code, tc.want)
		}
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/ui/", nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), "事故查询") {
		t.Fatal("missing operator UI")
	}
}
