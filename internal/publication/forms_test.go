package publication

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"static-host/internal/store"
)

const formsEmail = "forms-owner@example.com"

const formsManifest = `{"version":1,"forms":[{"id":"booking","title":"Booking","fields":[{"name":"phone","type":"tel","required":true}]},{"id":"feedback","title":"Feedback","fields":[{"name":"message","type":"text","required":true}]}]}`

const formsHTML = `<!doctype html><html><body><form data-site-form="booking" method="post" action="/old" ACTION="/ignored"><input name="phone" type="tel" required><button type="submit" disabled>Send</button><p data-site-form-note>Note</p></form><form data-site-form="feedback" method="POST"><input name="message" required><button type="submit" disabled>Send</button></form></body></html>`

const (
	bookingAction   = "https://forms.example.net/submit/f_901?a=1&b=2"
	feedbackAction  = "https://forms.example.net/submit/f_902"
	receiverActions = `{"actions":{"booking":"` + bookingAction + `","feedback":"` + feedbackAction + `"}}`
)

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

func formsFixture(t *testing.T, archive []byte, receiverURL, token string) (*Service, Identity, Site, UploadGrant, *sql.DB) {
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
	s, err := New(db, dir, Options{UploadOrigin: "http://localhost:8081", SiteSuffix: "localhost:8081", Local: true, FormsReceiverURL: receiverURL, FormsReceiverToken: token})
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

func TestPublishFormsRegistersAndRewritesOnlyMarkedForms(t *testing.T) {
	var requests atomic.Int32
	registrations := make(chan formsRegistration, 4)
	receiver := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer receiver-secret" || r.Header.Get("Content-Type") != "application/json" || r.Header.Get("Accept") != "application/json" {
			t.Errorf("receiver request headers: %s %+v", r.Method, r.Header)
		}
		key := r.Header.Get("Idempotency-Key")
		if len(key) != 64 {
			t.Errorf("bad idempotency key %q", key)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		digest := sha256.Sum256(body)
		if key != hex.EncodeToString(digest[:]) {
			t.Errorf("idempotency key does not hash body: %s", key)
		}
		var received formsRegistration
		if err := json.Unmarshal(body, &received); err != nil {
			t.Error(err)
		}
		registrations <- received
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, receiverActions)
	}))
	defer receiver.Close()
	archive := formsArchive(t, formsHTML, formsManifest)
	s, identity, site, grant, _ := formsFixture(t, archive, receiver.URL, "receiver-secret")
	s.formsReceiverTransport = receiver.Client().Transport
	published, err := s.Publish(context.Background(), identity, site.ID, grant.UploadID, 0, "forms-once", formsEmail)
	if err != nil {
		t.Fatal(err)
	}
	if calls := requests.Load(); calls != 1 {
		t.Fatalf("receiver calls = %d, want 1", calls)
	}
	received := <-registrations
	var manifest formsManifestV1
	if err := json.Unmarshal([]byte(formsManifest), &manifest); err != nil {
		t.Fatal(err)
	}
	want := formsRegistration{Version: 1, SiteID: site.ID, UploadID: grant.UploadID, SiteOrigin: site.URL, RecipientEmail: formsEmail, Forms: manifest.Forms}
	if !reflect.DeepEqual(received, want) {
		t.Fatalf("registration payload: %#v, want %#v", received, want)
	}
	got, err := osReadSiteFile(t, s, published, "index.html")
	if err != nil {
		t.Fatal(err)
	}
	wantHTML := strings.ReplaceAll(formsHTML, `action="/old" ACTION="/ignored"`, `action="https://forms.example.net/submit/f_901?a=1&amp;b=2"`)
	wantHTML = strings.ReplaceAll(wantHTML, `method="POST">`, `method="POST" action="`+feedbackAction+`">`)
	if got != wantHTML {
		t.Fatalf("unexpected published HTML: %s", got)
	}
	totalBytes := len(got)
	for _, unchanged := range []string{"forms.json", "site-forms.js", "site-forms.css"} {
		content, err := osReadSiteFile(t, s, published, unchanged)
		if err != nil {
			t.Fatal(err)
		}
		var want string
		switch unchanged {
		case "forms.json":
			want = formsManifest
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
	replay, err := s.Publish(context.Background(), identity, site.ID, grant.UploadID, 0, "forms-once", formsEmail)
	if err != nil || replay != published {
		t.Fatalf("replay = %+v, %v", replay, err)
	}
	if calls := requests.Load(); calls != 1 {
		t.Fatalf("replay called receiver: %d calls", calls)
	}
	_, err = s.Publish(context.Background(), identity, site.ID, grant.UploadID, 0, "forms-once", "other@example.com")
	formsErrorCode(t, err, "idempotency_conflict")
	_, err = s.Publish(context.Background(), identity, site.ID, grant.UploadID, 0, "forms-once", "")
	formsErrorCode(t, err, "idempotency_conflict")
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

func TestPublishFormsRejectsInvalidInputsBeforeReceiver(t *testing.T) {
	var calls atomic.Int32
	receiver := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		io.WriteString(w, `{"actions":{"booking":"https://forms.example.net/submit/b","feedback":"https://forms.example.net/submit/f"}}`)
	}))
	defer receiver.Close()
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
		{"unknown field key", formsHTML, strings.Replace(formsManifest, `"type":"tel"`, `"type":"tel","extra":true`, 1), formsEmail, "invalid_site_forms"},
		{"invalid manifest version", formsHTML, strings.Replace(formsManifest, `"version":1`, `"version":2`, 1), formsEmail, "invalid_site_forms"},
		{"field type mismatch", strings.Replace(formsHTML, `type="tel"`, `type="text"`, 1), formsManifest, formsEmail, "invalid_site_forms"},
		{"required mismatch", strings.Replace(formsHTML, ` name="phone" type="tel" required`, ` name="phone" type="tel"`, 1), formsManifest, formsEmail, "invalid_site_forms"},
		{"missing asset", formsHTML, formsManifest, formsEmail, "invalid_site_forms"},
		{"not configured", formsHTML, formsManifest, formsEmail, "forms_receiver_not_configured"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			archive := formsArchive(t, tc.html, tc.manifest)
			if tc.name == "missing asset" {
				archive = formsArchiveWithoutCSS(t, tc.html, tc.manifest)
			}
			endpoint, token := receiver.URL, "receiver-secret"
			if tc.name == "not configured" {
				endpoint, token = "", ""
			}
			s, identity, site, grant, _ := formsFixture(t, archive, endpoint, token)
			s.formsReceiverTransport = receiver.Client().Transport
			_, err := s.Publish(context.Background(), identity, site.ID, grant.UploadID, 0, "forms-invalid", tc.email)
			formsErrorCode(t, err, tc.want)
			if count := calls.Load(); count != 0 {
				t.Fatalf("receiver called for rejected publication (%d calls)", count)
			}
		})
	}
}

func formsArchiveWithoutCSS(t *testing.T, html, manifest string) []byte {
	return formsZIP(t, map[string]string{"index.html": html, "forms.json": manifest, "site-forms.js": "window.siteForms = true;"})
}

func TestPublishFormsReceiverFailuresPreservePreviousSite(t *testing.T) {
	var mode atomic.Value
	var calls atomic.Int32
	mode.Store("ok")
	entered, release := make(chan struct{}), make(chan struct{})
	receiver := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch mode.Load() {
		case "redirect":
			http.Redirect(w, r, "/must-not-follow", http.StatusFound)
		case "unavailable":
			w.WriteHeader(http.StatusServiceUnavailable)
		case "partial":
			io.WriteString(w, `{"actions":{"booking":"https://forms.example.net/submit/b"}}`)
		case "invalid URL":
			io.WriteString(w, `{"actions":{"booking":"https://forms.example.net/forms-owner%40example.com","feedback":"https://forms.example.net/submit/f"}}`)
		case "duplicate ID":
			io.WriteString(w, `{"actions":{"booking":"https://forms.example.net/submit/b","booking":"https://forms.example.net/submit/c","feedback":"https://forms.example.net/submit/f"}}`)
		case "slow":
			close(entered)
			<-release
			io.WriteString(w, receiverActions)
		default:
			io.WriteString(w, receiverActions)
		}
	}))
	defer receiver.Close()
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	archive := formsArchive(t, formsHTML, formsManifest)
	s, identity, site, grant, _ := formsFixture(t, archive, receiver.URL, "receiver-secret")
	s.formsReceiverTransport = receiver.Client().Transport
	published, err := s.Publish(context.Background(), identity, site.ID, grant.UploadID, 0, "initial-forms", formsEmail)
	if err != nil {
		t.Fatal(err)
	}
	oldBody, err := osReadSiteFile(t, s, published, "index.html")
	if err != nil {
		t.Fatal(err)
	}
	update, err := s.CreateUpload(context.Background(), identity, site.ID, "zip", published.Generation)
	if err != nil {
		t.Fatal(err)
	}
	updatedHTML := strings.Replace(formsHTML, "Note", "Updated booking", 1)
	putFormsUpload(t, s, update, formsArchive(t, updatedHTML, formsManifest))
	staging := filepath.Join(s.dataDir, "sites", "staging", update.UploadID, "index.html")
	for _, failureMode := range []string{"redirect", "unavailable", "partial", "invalid URL", "duplicate ID"} {
		t.Run(failureMode, func(t *testing.T) {
			mode.Store(failureMode)
			before := calls.Load()
			_, err := s.Publish(context.Background(), identity, site.ID, update.UploadID, published.Generation, "update", formsEmail)
			formsErrorCode(t, err, "forms_receiver_failed")
			if count := calls.Load(); count-before != 1 {
				t.Fatalf("receiver calls: %d, want one", count-before)
			}
			current, err := s.Get(context.Background(), identity.OwnerID, site.ID)
			if err != nil || current.Generation != published.Generation || current.SizeBytes != published.SizeBytes {
				t.Fatalf("failed update changed site: %+v %v", current, err)
			}
			body, err := osReadSiteFile(t, s, published, "index.html")
			if err != nil || body != oldBody {
				t.Fatalf("failed update changed active HTML: %q %v", body, err)
			}
			raw, err := os.ReadFile(staging)
			if err != nil || string(raw) != updatedHTML {
				t.Fatalf("failed update changed staged HTML: %q %v", raw, err)
			}
		})
	}
	mode.Store("slow")
	done := make(chan error, 1)
	go func() {
		_, err := s.Publish(context.Background(), identity, site.ID, update.UploadID, published.Generation, "update", formsEmail)
		done <- err
	}()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("retry stopped before registration: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("retry did not reach receiver")
	}
	get := make(chan string, 1)
	go func() {
		r := httptest.NewRequest(http.MethodGet, published.URL+"/index.html", nil)
		w := httptest.NewRecorder()
		s.SiteHandler().ServeHTTP(w, r)
		get <- w.Body.String()
	}()
	select {
	case body := <-get:
		if body != oldBody {
			t.Fatalf("GET during registration: %q", body)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("GET waited for receiver")
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	current, err := s.Get(context.Background(), identity.OwnerID, site.ID)
	if err != nil || current.Generation != published.Generation+1 {
		t.Fatalf("retry did not publish: %+v %v", current, err)
	}
	body, err := osReadSiteFile(t, s, current, "index.html")
	if err != nil || !strings.Contains(body, "Updated booking") {
		t.Fatalf("GET after retry: %q %v", body, err)
	}
}

func TestPublishFormsLegacyZIPWithoutIntegration(t *testing.T) {
	const body = `<!doctype html><!-- <form data-site-form=not-a-form> --><script>const form = '<form data-site-form=also-not-a-form>'</script><form action="/keep"><input name="q" data-site-form=ignored></form>`
	archive := formsZIP(t, map[string]string{"index.html": body, "forms.json": `{"forms":"legacy"}`})
	s, identity, site, grant, _ := formsFixture(t, archive, "", "")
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
	receiver := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, receiverActions)
	}))
	defer receiver.Close()
	s, identity, site, grant, _ := formsFixture(t, archive, receiver.URL, "receiver-secret")
	s.formsReceiverTransport = receiver.Client().Transport
	published, err := s.Publish(context.Background(), identity, site.ID, grant.UploadID, 0, "multiple-pages", formsEmail)
	if err != nil {
		t.Fatal(err)
	}
	got, err := osReadSiteFile(t, s, published, "index.html")
	if err != nil || !strings.Contains(got, `action="/untouched"`) || !strings.Contains(got, "/submit/f_901") {
		t.Fatalf("index: %q %v", got, err)
	}
	got, err = osReadSiteFile(t, s, published, "more/form.HTM")
	if err != nil || !strings.Contains(got, "/submit/f_901") || !strings.Contains(got, "/submit/f_902") {
		t.Fatalf("secondary HTML: %q %v", got, err)
	}
}
