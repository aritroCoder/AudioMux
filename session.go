package main

import "net/http"

// The Android WebView receives a private session URL over JNI. Other apps on
// the phone cannot use the loopback API without that random session cookie.
func sessionHandler(next http.Handler, token string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.Method == http.MethodGet && r.URL.Path == "/session/"+token {
			http.SetCookie(w, &http.Cookie{Name: "audiomux_session", Value: token,
				Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode})
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}
		cookie, err := r.Cookie("audiomux_session")
		if err != nil || cookie.Value != token {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}
