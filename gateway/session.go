package gateway

import (
	"crypto/rand"
	"net/http"
	"strings"
	"sync"
	"time"
)

const sessionLifetime = 8 * time.Hour
const sessionCookie = "voyantia_dashboard"

type dashboardSession struct {
	token   string
	expires time.Time
}

type dashboardSessions struct {
	mu      sync.Mutex
	entries map[string]dashboardSession
}

func (s *dashboardSessions) lookup(r *http.Request) string {
	cookie, err := r.Cookie(sessionCookie)
	if err != nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	session, ok := s.entries[cookie.Value]
	if !ok {
		return ""
	}
	if !time.Now().Before(session.expires) {
		delete(s.entries, cookie.Value)
		return ""
	}
	return session.token
}

func setSessionCookie(w http.ResponseWriter, r *http.Request, id string, age int) {
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: id, Path: "/", MaxAge: age, HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https"})
}

func (s *dashboardSessions) login(w http.ResponseWriter, r *http.Request) {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, session := range s.entries {
		if !now.Before(session.expires) {
			delete(s.entries, id)
		}
	}
	if previous, err := r.Cookie(sessionCookie); err == nil {
		delete(s.entries, previous.Value)
	}
	if len(s.entries) >= 4096 {
		writeError(w, 503, "登录会话已满，请稍后再试")
		return
	}
	id := rand.Text()
	s.entries[id] = dashboardSession{token: strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), expires: now.Add(sessionLifetime)}
	setSessionCookie(w, r, id, int(sessionLifetime.Seconds()))
	w.WriteHeader(http.StatusNoContent)
}

func (s *dashboardSessions) logout(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if cookie, err := r.Cookie(sessionCookie); err == nil {
		s.mu.Lock()
		delete(s.entries, cookie.Value)
		s.mu.Unlock()
	}
	setSessionCookie(w, r, "", -1)
	w.WriteHeader(http.StatusNoContent)
}

func (s *dashboardSessions) authenticate(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "" {
			if token := s.lookup(r); token != "" {
				r.Header.Set("Authorization", "Bearer "+token)
			}
		}
		next(w, r)
	}
}
