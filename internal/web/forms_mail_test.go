package web

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"static-host/internal/store"
)

func TestFormsMailAPI(t *testing.T) {
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	s, err := New(db, testCipher(t), "http://127.0.0.1:8080", "long-password-one", testPublications(t, db))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("INSERT INTO sessions VALUES(?,1,?,?,?)", digest("session"), "csrf", 0, s.Now().Unix()+1000); err != nil {
		t.Fatal(err)
	}
	requestPath := func(path, method, body string, cookie bool, csrf, origin string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, s.Origin+path, strings.NewReader(body))
		if cookie {
			r.AddCookie(&http.Cookie{Name: "static_host_session", Value: "session"})
		}
		if body != "" {
			r.Header.Set("Content-Type", "application/json")
		}
		r.Header.Set("Origin", origin)
		r.Header.Set("X-CSRF-Token", csrf)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w
	}
	request := func(method, body string, cookie bool, csrf, origin string) *httptest.ResponseRecorder {
		return requestPath("/api/forms-mail", method, body, cookie, csrf, origin)
	}
	origin := "http://127.0.0.1:8080"
	if w := request("GET", "", false, "", ""); w.Code != 401 {
		t.Fatal(w.Code)
	}
	for _, tc := range []struct {
		method, body, csrf, origin string
		cookie                     bool
		status                     int
		code                       string
	}{
		{"GET", "", "", "", true, 405, "method_not_allowed"},
		{"POST", "", "csrf", origin, false, 401, "unauthorized"},
		{"POST", "", "", origin, true, 403, "forbidden"},
		{"POST", "", "csrf", "http://evil.example", true, 403, "forbidden"},
		{"POST", `{"host":"other.example.org"}`, "csrf", origin, true, 400, "invalid_request"},
		{"POST", "", "csrf", origin, true, 409, "smtp_not_configured"},
	} {
		w := requestPath("/api/forms-mail/check", tc.method, tc.body, tc.cookie, tc.csrf, tc.origin)
		if w.Code != tc.status || w.Body.String() != "{\"error\":\""+tc.code+"\"}\n" {
			t.Fatalf("SMTP check: %d %q, want %d %s", w.Code, w.Body.String(), tc.status, tc.code)
		}
	}
	body := `{"enabled":true,"host":"mail.example.com","port":587,"username":"sender@example.com","password":"private-secret","subject_template":"Subject {{form_title}}","body_template":"{{fields}}"}`
	for _, tc := range []struct{ csrf, origin string }{{"", origin}, {"csrf", "http://evil.example"}} {
		if w := request("PUT", body, true, tc.csrf, tc.origin); w.Code != 403 {
			t.Fatal(w.Code)
		}
	}
	s.Origin = "http://192.0.2.1:8080"
	if w := request("PUT", body, true, "csrf", s.Origin); w.Code != 403 || w.Body.String() != "{\"error\":\"https_required\"}\n" {
		t.Fatal(w.Code, w.Body)
	}
	s.Origin = origin
	w := request("PUT", body, true, "csrf", origin)
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	assertSafe := func(w *httptest.ResponseRecorder) {
		t.Helper()
		var result map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		if _, ok := result["password"]; ok || bytes.Contains(w.Body.Bytes(), []byte("private-secret")) || result["password_set"] != true {
			t.Fatal(w.Body)
		}
	}
	assertSafe(w)
	w = request("GET", "", true, "", "")
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	assertSafe(w)
	var ciphertext []byte
	if err := db.QueryRow("SELECT smtp_password_ciphertext FROM forms_mail_settings WHERE id=1").Scan(&ciphertext); err != nil || len(ciphertext) == 0 || bytes.Contains(ciphertext, []byte("private-secret")) {
		t.Fatal("invalid ciphertext", err)
	}
	updated := `{"enabled":false,"host":"mail.example.com","port":587,"username":"sender@example.com","password":"","subject_template":"Changed {{form_title}}","body_template":"{{fields}}"}`
	w = request("PUT", updated, true, "csrf", origin)
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	assertSafe(w)
	var after []byte
	if err := db.QueryRow("SELECT smtp_password_ciphertext FROM forms_mail_settings WHERE id=1").Scan(&after); err != nil || !bytes.Equal(ciphertext, after) {
		t.Fatal("password changed", err)
	}
	for _, tc := range []struct{ body, code string }{
		{strings.Replace(updated, "mail.example.com", "other.example.com", 1), "smtp_password_required"},
		{strings.Replace(updated, "{{fields}}", "{{unknown}}", 1), "invalid_mail_template"},
		{strings.Replace(updated, "Changed {{form_title}}", " ", 1), "invalid_mail_template"},
		{strings.Replace(updated, `"host":`, `"password_set":true,"host":`, 1), "invalid_request"},
	} {
		w = request("PUT", tc.body, true, "csrf", origin)
		if w.Code != 400 || !strings.Contains(w.Body.String(), tc.code) {
			t.Fatal(w.Code, w.Body)
		}
	}
	w = request("GET", "", true, "", "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Changed {{form_title}}") || !strings.Contains(w.Body.String(), `"enabled":false`) || !strings.Contains(w.Body.String(), "mail.example.com") {
		t.Fatal(w.Code, w.Body)
	}
}
