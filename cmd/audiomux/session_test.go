package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestAndroidSession(t *testing.T) {
	h := sessionHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}), "private-token")
	for _, value := range []string{"", "wrong"} {
		r := httptest.NewRequest("GET", "http://127.0.0.1/api/state", nil)
		if value != "" {
			r.AddCookie(&http.Cookie{Name: "audiomux_session", Value: value})
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusForbidden {
			t.Fatalf("cookie %q: status %d", value, w.Code)
		}
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "http://127.0.0.1/session/private-token", nil))
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/" {
		t.Fatalf("login: %d %v", w.Code, w.Header())
	}
	cookies := w.Result().Cookies()
	if len(cookies) != 1 || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteStrictMode {
		t.Fatalf("session cookie: %v", cookies)
	}
	r := httptest.NewRequest("POST", "http://127.0.0.1/api/command", nil)
	r.AddCookie(cookies[0])
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusNoContent {
		t.Fatalf("authenticated API: %d", w.Code)
	}
}
