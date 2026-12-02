package publication

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"static-host/internal/auth"
	"static-host/internal/store"
)

const formsEmail = "forms-owner@example.com"

const formsManifest = `{"version":1,"forms":[{"id":"booking","title":"Booking","fields":[{"name":"phone","type":"tel","required":true}]},{"id":"feedback","title":"Feedback","fields":[{"name":"message","type":"text","required":true}]}]}`

const formsHTML = `<!doctype html><html><body><form data-site-form="booking" method="post" action="/old" ACTION="/ignored"><input name="phone" type="tel" required><button type="submit" disabled>Send</button><p data-site-form-note>Note</p></form><form data-site-form="feedback" method="POST"><input name="message" required><button type="submit" disabled>Send</button></form></body></html>`

const formsSender = "sender@example.com"
const formsPassword = " smtp app password "

var actionAttr = regexp.MustCompile(`action="([^"]+` + regexp.QuoteMeta(formActionPrefix) + `/[0-9a-f]{32})"`)

func formActions(t *testing.T, html, siteURL string, count int) []string {
	t.Helper()
	matches := actionAttr.FindAllStringSubmatch(html, -1)
	if len(matches) != count {
		t.Fatalf("action count = %d, want %d: %s", len(matches), count, html)
	}
	actions := make([]string, len(matches))
	for i, match := range matches {
		if !strings.HasPrefix(match[1], siteURL+formActionPrefix+"/") {
			t.Fatalf("not a system action: %s", match[1])
		}
		actions[i] = match[1]
	}
	return actions
}

func saveTestFormsMail(t *testing.T, s *Service, host string, port int, enabled bool, password *string, subject, body string) {
	t.Helper()
	_, err := s.SaveFormsMailSettings(t.Context(), FormsMailSettingsInput{
		Enabled: &enabled, Host: host, Port: port, Username: formsSender, Password: password,
		SubjectTemplate: subject, BodyTemplate: body,
	})
	if err != nil {
		t.Fatal(err)
	}
}

func formsArchive(t *testing.T, html, manifest string) []byte {
	t.Helper()
	return formsZIP(t, map[string]string{
		"index.html": html, "forms.json": manifest, "site-forms.js": "window.siteForms = true;", "site-forms.css": ".form { display: block; }",
	})
}

func formsZIP(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var out bytes.Buffer
	zw := zip.NewWriter(&out)
	for name, body := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = io.WriteString(w, body); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func formsFixture(t *testing.T, archive []byte) (*Service, Identity, Site, UploadGrant, *sql.DB) {
	t.Helper()
	dir := t.TempDir()
	db, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	keyHash := sha256.Sum256([]byte("forms-test-key"))
	if _, err = db.Exec("INSERT INTO agent_keys(id,owner_id,name,token_hash,created_at) VALUES('forms-key',1,'test',?,1)", keyHash[:]); err != nil {
		t.Fatal(err)
	}
	key, err := auth.LoadKeyCipher(dir, db)
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(db, dir, Options{UploadOrigin: "http://localhost:8081", SiteSuffix: "localhost:8081", Local: true, FormsMailCipher: key})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	identity := Identity{OwnerID: 1, KeyID: "forms-key"}
	site, err := s.Create(context.Background(), 1, "forms-site")
	if err != nil {
		t.Fatal(err)
	}
	grant, err := s.CreateUpload(context.Background(), identity, site.ID, "zip", 0)
	if err != nil {
		t.Fatal(err)
	}
	putFormsUpload(t, s, grant, archive)
	return s, identity, site, grant, db
}

func putFormsUpload(t *testing.T, s *Service, grant UploadGrant, archive []byte) {
	t.Helper()
	request := httptest.NewRequest(http.MethodPut, grant.UploadURL, bytes.NewReader(archive))
	request.Header.Set("Content-Type", "application/zip")
	response := httptest.NewRecorder()
	s.UploadHandler().ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("upload: %d %s", response.Code, response.Body.String())
	}
}

func formsErrorCode(t *testing.T, err error, want string) {
	t.Helper()
	var pubErr *Error
	if !errors.As(err, &pubErr) || pubErr.Code != want {
		t.Fatalf("error = %v, want %s", err, want)
	}
}

func TestPublishFormsRewritesOnlyMarkedForms(t *testing.T) {
	archive := formsArchive(t, formsHTML, formsManifest)
	s, identity, site, grant, db := formsFixture(t, archive)
	// A configured but unreachable SMTP peer must not prevent publication.
	password := formsPassword
	saveTestFormsMail(t, s, "127.0.0.1", 1, true, &password, defaultFormsMailSubject, defaultFormsMailBody)
	published, err := s.Publish(context.Background(), identity, site.ID, grant.UploadID, 0, "forms-once", formsEmail)
	if err != nil {
		t.Fatal(err)
	}
	var bindings int
	err = db.QueryRow(`SELECT count(*) FROM site_form_actions WHERE site_id=? AND content_dir=? AND recipient_email=?`, site.ID, grant.UploadID, formsEmail).Scan(&bindings)
	if err != nil || bindings != 2 {
		t.Fatalf("stored %d bindings, want 2: %v", bindings, err)
	}
	got, err := osReadSiteFile(t, s, published, "index.html")
	if err != nil {
		t.Fatal(err)
	}
	actions := formActions(t, got, site.URL, 2)
	if actions[0] == actions[1] || strings.Contains(got, formsEmail) {
		t.Fatalf("public actions are not distinct opaque URLs: %s", got)
	}
	wantHTML := strings.Replace(formsHTML, `action="/old" ACTION="/ignored"`, `action="`+actions[0]+`"`, 1)
	wantHTML = strings.Replace(wantHTML, `method="POST">`, `method="POST" action="`+actions[1]+`">`, 1)
	if got != wantHTML {
		t.Fatalf("unexpected published HTML: %s", got)
	}
	totalBytes := len(got) + len(formsManifest)
	for _, unchanged := range []string{"site-forms.js", "site-forms.css"} {
		content, err := osReadSiteFile(t, s, published, unchanged)
		if err != nil {
			t.Fatal(err)
		}
		var want string
		switch unchanged {
		case "site-forms.js":
			want = "window.siteForms = true;"
		case "site-forms.css":
			want = ".form { display: block; }"
		}
		if content != want {
			t.Errorf("%s changed: %q", unchanged, content)
		}
		totalBytes += len(content)
	}
	if published.SizeBytes != int64(totalBytes) || published.FileCount != 4 {
		t.Fatalf("published size/count = %d/%d, want %d/4", published.SizeBytes, published.FileCount, totalBytes)
	}
	// The staging source byte slice remains the original ZIP, with no injected action.
	zr, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range zr.File {
		if file.Name == "index.html" {
			r, e := file.Open()
			if e != nil {
				t.Fatal(e)
			}
			b, e := io.ReadAll(r)
			r.Close()
			if e != nil || string(b) != formsHTML {
				t.Fatalf("source ZIP HTML changed: %q %v", b, e)
			}
		}
	}
	saveTestFormsMail(t, s, "127.0.0.1", 1, false, nil, defaultFormsMailSubject, defaultFormsMailBody)
	replay, err := s.Publish(context.Background(), identity, site.ID, grant.UploadID, 0, "forms-once", formsEmail)
	if err != nil || replay != published {
		t.Fatalf("replay = %+v, %v", replay, err)
	}
	_, err = s.Publish(context.Background(), identity, site.ID, grant.UploadID, 0, "forms-once", "other@example.com")
	formsErrorCode(t, err, "idempotency_conflict")
	_, err = s.Publish(context.Background(), identity, site.ID, grant.UploadID, 0, "forms-once", "")
	formsErrorCode(t, err, "idempotency_conflict")
}

func TestRepublishFormsIgnoresManifestRecipient(t *testing.T) {
	ctx := t.Context()
	s, identity, site, grant, db := formsFixture(t, formsArchive(t, formsHTML, formsManifest))
	password := formsPassword
	saveTestFormsMail(t, s, "127.0.0.1", 1, true, &password, defaultFormsMailSubject, defaultFormsMailBody)
	published, err := s.Publish(ctx, identity, site.ID, grant.UploadID, 0, "initial", formsEmail)
	if err != nil {
		t.Fatal(err)
	}

	update, err := s.CreateUpload(ctx, identity, site.ID, "zip", published.Generation)
	if err != nil {
		t.Fatal(err)
	}
	manifest := strings.Replace(formsManifest, `"version":1`, `"version":1,"formsRecipientEmail":"archive-only@example.com"`, 1)
	putFormsUpload(t, s, update, formsArchive(t, formsHTML, manifest))
	_, err = s.Publish(ctx, identity, site.ID, update.UploadID, published.Generation, "missing-recipient", "")
	formsErrorCode(t, err, "forms_recipient_required")
	replacement, err := s.Publish(ctx, identity, site.ID, update.UploadID, published.Generation, "replacement", formsEmail)
	if err != nil {
		t.Fatal(err)
	}
	if replacement.Generation != published.Generation+1 {
		t.Fatalf("replacement generation = %d, want %d", replacement.Generation, published.Generation+1)
	}
	var bindings int
	err = db.QueryRow(`SELECT count(*) FROM site_form_actions WHERE site_id=? AND content_dir=? AND recipient_email=?`, site.ID, update.UploadID, formsEmail).Scan(&bindings)
	if err != nil || bindings != 2 {
		t.Fatalf("stored %d replacement bindings to the publish recipient, want 2: %v", bindings, err)
	}
	addServingDomain(t, db, "forms-domain", site.ID, "forms.example.org", "active", "forms-probe-token")
	for _, origin := range []string{site.URL, "http://forms.example.org"} {
		r := httptest.NewRequest(http.MethodGet, origin+"/index.html", nil)
		w := httptest.NewRecorder()
		s.SiteHandler().ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("site unavailable at %s: %d", origin, w.Code)
		}
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			for _, path := range []string{"/forms.json", "/%66orms.json", "/forms%2ejson", "/forms.json?download=1", "/forms.json/", "//forms.json", "/./forms.json", "/x/../forms.json"} {
				t.Run(origin+"/"+method+path, func(t *testing.T) {
					r := httptest.NewRequest(method, origin+path, nil)
					r.Header.Set("Range", "bytes=0-20")
					w := httptest.NewRecorder()
					s.SiteHandler().ServeHTTP(w, r)
					if w.Code != http.StatusNotFound || strings.Contains(w.Body.String(), "archive-only@example.com") {
						t.Fatalf("manifest response = %d %q", w.Code, w.Body.String())
					}
				})
			}
		}
	}
}

// osReadSiteFile uses the public handler so the assertion covers the published snapshot.
func osReadSiteFile(t *testing.T, s *Service, site Site, path string) (string, error) {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, site.URL+"/"+path, nil)
	w := httptest.NewRecorder()
	s.SiteHandler().ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		return "", errors.New(w.Body.String())
	}
	return w.Body.String(), nil
}

func TestPublishFormsRejectsInvalidInputs(t *testing.T) {
	cases := []struct {
		name, html, manifest, email, want string
	}{
		{"missing recipient", formsHTML, formsManifest, "", "forms_recipient_required"},
		{"invalid recipient", formsHTML, formsManifest, "not-an-email", "invalid_forms_recipient_email"},
		{"unknown form id", strings.Replace(formsHTML, `data-site-form="feedback"`, `data-site-form="unknown"`, 1), formsManifest, formsEmail, "invalid_site_forms"},
		{"absent form id", strings.Replace(formsHTML, `data-site-form="feedback" `, "", 1), formsManifest, formsEmail, "invalid_site_forms"},
		{"duplicate marker", strings.Replace(formsHTML, `data-site-form="booking"`, `data-site-form="booking" DATA-SITE-FORM="other"`, 1), formsManifest, formsEmail, "invalid_site_forms"},
		{"duplicate method", strings.Replace(formsHTML, `method="post"`, `method="post" METHOD="get"`, 1), formsManifest, formsEmail, "invalid_site_forms"},
		{"nested form omitted by parser", strings.Replace(formsHTML, `</form><form`, `<form`, 1), formsManifest, formsEmail, "invalid_site_forms"},
		{"ignored template form", strings.Replace(formsHTML, `<form data-site-form="feedback"`, `<template><form data-site-form="feedback"`, 1), formsManifest, formsEmail, "invalid_site_forms"},
		{"foreign form", strings.Replace(formsHTML, `<form data-site-form="feedback"`, `<svg><form data-site-form="feedback"`, 1), formsManifest, formsEmail, "invalid_site_forms"},
		{"overridden submit", strings.Replace(formsHTML, `type="submit" disabled`, `type="submit" formaction="/other" disabled`, 1), formsManifest, formsEmail, "invalid_site_forms"},
		{"wrong enctype", strings.Replace(formsHTML, `method="post"`, `method="post" enctype="multipart/form-data"`, 1), formsManifest, formsEmail, "invalid_site_forms"},
		{"file input", strings.Replace(formsHTML, `type="tel"`, `type="file"`, 1), strings.Replace(formsManifest, `"tel"`, `"file"`, 1), formsEmail, "invalid_site_forms"},
		{"missing required flag", formsHTML, strings.Replace(formsManifest, `,"required":true`, "", 1), formsEmail, "invalid_site_forms"},
		{"non-string field label", formsHTML, strings.Replace(formsManifest, `"type":"tel"`, `"type":"tel","label":true`, 1), formsEmail, "invalid_site_forms"},
		{"multiline field label", formsHTML, strings.Replace(formsManifest, `"type":"tel"`, `"type":"tel","label":"Телефон\nдля связи"`, 1), formsEmail, "invalid_site_forms"},
		{"unknown field key", formsHTML, strings.Replace(formsManifest, `"type":"tel"`, `"type":"tel","extra":true`, 1), formsEmail, "invalid_site_forms"},
		{"unknown manifest key", formsHTML, strings.Replace(formsManifest, `"version":1`, `"version":1,"extra":true`, 1), formsEmail, "invalid_site_forms"},
		{"invalid manifest version", formsHTML, strings.Replace(formsManifest, `"version":1`, `"version":2`, 1), formsEmail, "invalid_site_forms"},
		{"field type mismatch", strings.Replace(formsHTML, `type="tel"`, `type="text"`, 1), formsManifest, formsEmail, "invalid_site_forms"},
		{"required mismatch", strings.Replace(formsHTML, ` name="phone" type="tel" required`, ` name="phone" type="tel"`, 1), formsManifest, formsEmail, "invalid_site_forms"},
		{"missing asset", formsHTML, formsManifest, formsEmail, "invalid_site_forms"},
		{"not configured", formsHTML, formsManifest, formsEmail, "forms_mail_not_configured"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			archive := formsArchive(t, tc.html, tc.manifest)
			if tc.name == "missing asset" {
				archive = formsArchiveWithoutCSS(t, tc.html, tc.manifest)
			}
			s, identity, site, grant, _ := formsFixture(t, archive)
			_, err := s.Publish(context.Background(), identity, site.ID, grant.UploadID, 0, "forms-invalid", tc.email)
			formsErrorCode(t, err, tc.want)
		})
	}
}

func formsArchiveWithoutCSS(t *testing.T, html, manifest string) []byte {
	return formsZIP(t, map[string]string{"index.html": html, "forms.json": manifest, "site-forms.js": "window.siteForms = true;"})
}

func TestPublishFormsSwitchRollbackKeepsPreviousActions(t *testing.T) {
	archive := formsArchive(t, formsHTML, formsManifest)
	s, identity, site, grant, db := formsFixture(t, archive)
	password := formsPassword
	saveTestFormsMail(t, s, "127.0.0.1", 1, true, &password, defaultFormsMailSubject, defaultFormsMailBody)
	published, err := s.Publish(t.Context(), identity, site.ID, grant.UploadID, 0, "initial", formsEmail)
	if err != nil {
		t.Fatal(err)
	}
	html, err := osReadSiteFile(t, s, published, "index.html")
	if err != nil {
		t.Fatal(err)
	}
	actions := formActions(t, html, site.URL, 2)
	update, err := s.CreateUpload(t.Context(), identity, site.ID, "zip", published.Generation)
	if err != nil {
		t.Fatal(err)
	}
	putFormsUpload(t, s, update, archive)
	if _, err = db.Exec(`CREATE TRIGGER reject_action BEFORE INSERT ON site_form_actions BEGIN SELECT RAISE(ABORT, 'denied'); END`); err != nil {
		t.Fatal(err)
	}
	_, err = s.Publish(t.Context(), identity, site.ID, update.UploadID, published.Generation, "fails", formsEmail)
	formsErrorCode(t, err, "service_unavailable")
	old, err := osReadSiteFile(t, s, published, "index.html")
	if err != nil || old != html {
		t.Fatalf("failed switch altered previous snapshot: %v", err)
	}
	// An invalid body reaches the old binding without attempting SMTP.
	postForm(t, s, actions[0], "", urlEncoded, "unregistered=value", http.StatusBadRequest)
}

func TestPublishFormsLegacyZIPWithoutIntegration(t *testing.T) {
	const body = `<!doctype html><!-- <form data-site-form=not-a-form> --><script>const form = '<form data-site-form=also-not-a-form>'</script><form action="/keep"><input name="q" data-site-form=ignored></form>`
	archive := formsZIP(t, map[string]string{"index.html": body, "forms.json": `{"forms":"legacy"}`})
	s, identity, site, grant, _ := formsFixture(t, archive)
	published, err := s.Publish(context.Background(), identity, site.ID, grant.UploadID, 0, "legacy", "")
	if err != nil {
		t.Fatal(err)
	}
	got, err := osReadSiteFile(t, s, published, "index.html")
	if err != nil || got != body {
		t.Fatalf("legacy HTML changed: %q %v", got, err)
	}
	_, err = s.Publish(context.Background(), identity, site.ID, grant.UploadID, 0, "legacy", formsEmail)
	formsErrorCode(t, err, "idempotency_conflict")
}

func TestPublishFormsAcrossPagesAndExplicitOwners(t *testing.T) {
	const top = `<!doctype html><form data-site-form="booking" method="post" id="book"><input name="ignored" form="ordinary"></form><form id="ordinary" action="/untouched"></form><input form="book" name="phone" type="TEL" required>`
	const second = `<!doctype html><form data-site-form="booking" method="POST"><input name="phone" type="tel" required></form><form data-site-form="feedback" method="post"><input name="message" type="unknown" required></form>`
	archive := formsZIP(t, map[string]string{
		"index.html": top, "more/form.HTM": second, "forms.json": formsManifest, "site-forms.js": "js", "site-forms.css": "css",
	})
	s, identity, site, grant, _ := formsFixture(t, archive)
	password := formsPassword
	saveTestFormsMail(t, s, "127.0.0.1", 1, true, &password, defaultFormsMailSubject, defaultFormsMailBody)
	published, err := s.Publish(context.Background(), identity, site.ID, grant.UploadID, 0, "multiple-pages", formsEmail)
	if err != nil {
		t.Fatal(err)
	}
	got, err := osReadSiteFile(t, s, published, "index.html")
	if err != nil || !strings.Contains(got, `action="/untouched"`) {
		t.Fatalf("index: %q %v", got, err)
	}
	indexActions := formActions(t, got, site.URL, 1)
	got, err = osReadSiteFile(t, s, published, "more/form.HTM")
	if err != nil {
		t.Fatalf("secondary HTML: %q %v", got, err)
	}
	moreActions := formActions(t, got, site.URL, 2)
	if moreActions[0] != indexActions[0] || moreActions[0] == moreActions[1] {
		t.Fatalf("repeated and distinct form actions on second page: %v", moreActions)
	}
}
