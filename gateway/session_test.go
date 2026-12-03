package gateway

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"voyantia/state"
)

func TestDashboardRefreshAndLogout(t *testing.T) {
	store, err := state.Open(t.Context(), "memory", "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	c := control{store: store, ctx: t.Context(), cfg: Config{AdminToken: "admin"}, log: testLogger()}
	h, err := c.handler()
	if err != nil {
		t.Fatal(err)
	}
	var cookie *http.Cookie
	send := func(method, path, token, site string, want int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, nil)
		if cookie != nil {
			r.AddCookie(cookie)
		}
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		if site != "" {
			r.Header.Set("Sec-Fetch-Site", site)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s: %d, want %d", method, path, w.Code, want)
		}
		return w
	}
	send("GET", "/ui/", "", "", 303)
	if w := send("GET", "/ui/incidents.html", "", "", 303); w.Header().Get("Location") != "/ui/login.html?next=incidents" {
		t.Fatal("incident return path lost")
	}
	if w := send("GET", "/ui/agent-ingress.html?agent=sre", "", "", 303); w.Header().Get("Location") != "/ui/gateway.html?agent=sre" {
		t.Fatal("legacy ingress bookmark lost its target")
	}
	if w := send("GET", "/ui/gateway.html?agent=sre", "", "", 303); w.Header().Get("Location") != "/ui/login.html?next=gateway&agent=sre" {
		t.Fatal("gateway login return path lost")
	}
	send("GET", "/v1/dashboard/incidents", "", "", 401)
	send("POST", "/v1/dashboard/login", "wrong", "", 401)
	login := send("POST", "/v1/dashboard/login", "admin", "same-origin", 204)
	cookie = login.Result().Cookies()[0]
	if !cookie.HttpOnly || cookie.Value == "admin" || cookie.MaxAge <= 0 || cookie.SameSite != http.SameSiteStrictMode {
		t.Fatal("invalid session cookie")
	}
	send("GET", "/ui/", "", "", 200)
	send("GET", "/ui/", "", "", 200)
	send("GET", "/ui/incidents.html", "", "", 200)
	send("GET", "/ui/gateway.html", "", "", 200)
	send("GET", "/v1/dashboard/incidents", "", "", 200)
	send("GET", "/v1/dashboard/incidents/missing", "", "", 404)
	send("POST", "/v1/incidents/missing/retry", "", "", 401)
	send("POST", "/v1/dashboard/logout", "", "cross-site", 403)
	send("POST", "/v1/dashboard/logout", "", "same-origin", 204)
	send("GET", "/ui/", "", "", 303)
	send("GET", "/v1/dashboard", "", "", 401)
	send("GET", "/v1/dashboard/incidents", "", "", 401)
	s := dashboardSessions{entries: map[string]dashboardSession{cookie.Value: {token: "expired", expires: time.Now().Add(-time.Second)}}}
	r := httptest.NewRequest("GET", "/ui/", nil)
	r.AddCookie(cookie)
	if s.lookup(r) != "" {
		t.Fatal("expired session accepted")
	}
}
