package publication

import (
	"bufio"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"fmt"
	"io"
	"math/big"
	"mime"
	"mime/quotedprintable"
	"net"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

func postForm(t *testing.T, s *Service, action, origin, contentType, body string, status int) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, action, strings.NewReader(body))
	if origin != "" {
		r.Header.Set("Origin", origin)
	}
	r.Header.Set("Content-Type", contentType)
	w := httptest.NewRecorder()
	s.SiteHandler().ServeHTTP(w, r)
	if w.Code != status || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Content-Type") != "text/plain; charset=utf-8" {
		t.Fatalf("POST %s: %d %q %v, want status %d and non-cacheable text", action, w.Code, w.Body.String(), w.Header(), status)
	}
	return w
}

type formSMTPMessage struct {
	from, to, data string
}

func testFormSMTP(t *testing.T, checkOnly bool, rejectDATA <-chan struct{}, reachedDATA chan<- struct{}) (string, int, *x509.CertPool, <-chan formSMTPMessage, <-chan error) {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	cert := &x509.Certificate{
		SerialNumber: big.NewInt(1), NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, pub, key)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(parsed)
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	messages := make(chan formSMTPMessage, 10)
	errs := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; ; i++ {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			var reject <-chan struct{}
			if i == 2 {
				reject = rejectDATA
			}
			message, err := acceptFormMail(conn, tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, checkOnly, reject, reachedDATA)
			if err != nil {
				errs <- err
				return
			}
			messages <- message
		}
	}()
	t.Cleanup(func() {
		_ = l.Close()
		<-done
		select {
		case err := <-errs:
			t.Error(err)
		default:
		}
	})
	return "127.0.0.1", l.Addr().(*net.TCPAddr).Port, roots, messages, errs
}

func acceptFormMail(conn net.Conn, cert tls.Certificate, checkOnly bool, reject <-chan struct{}, reached chan<- struct{}) (formSMTPMessage, error) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(4 * time.Second))
	var message formSMTPMessage
	reader := textproto.NewReader(bufio.NewReader(conn))
	var secure bool
	steps := []struct{ reply, prefix string }{
		{"220 smtp.test ESMTP", "EHLO "},
		{"250-smtp.test\r\n250 STARTTLS", "STARTTLS"},
		{"", "EHLO "},
		{"250-smtp.test\r\n250 AUTH PLAIN", "AUTH PLAIN "},
		{"235 Authenticated", "MAIL FROM:<" + formsSender + ">"},
		{"250 OK", "RCPT TO:<" + formsEmail + ">"},
		{"250 OK", "DATA"},
	}
	if checkOnly {
		steps = steps[:4]
	}
	for _, step := range steps {
		if step.reply != "" {
			if _, err := fmt.Fprint(conn, step.reply+"\r\n"); err != nil {
				return message, err
			}
		}
		line, err := reader.ReadLine()
		if err != nil || !strings.HasPrefix(line, step.prefix) {
			return message, fmt.Errorf("SMTP did not reach %s: %v", step.prefix, err)
		}
		switch step.prefix {
		case "STARTTLS":
			if _, err := fmt.Fprint(conn, "220 Ready for TLS\r\n"); err != nil {
				return message, err
			}
			tlsConn := tls.Server(conn, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
			if err := tlsConn.Handshake(); err != nil {
				return message, err
			}
			conn, secure = tlsConn, true
			reader = textproto.NewReader(bufio.NewReader(conn))
		case "AUTH PLAIN ":
			auth, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(line, step.prefix))
			if !secure || err != nil || string(auth) != "\x00"+formsSender+"\x00"+formsPassword {
				return message, fmt.Errorf("unexpected SMTP authentication")
			}
		}
		if strings.HasPrefix(step.prefix, "MAIL FROM:") {
			message.from = line
		}
		if strings.HasPrefix(step.prefix, "RCPT TO:") {
			message.to = line
		}
	}
	if checkOnly {
		if _, err := fmt.Fprint(conn, "235 Authenticated\r\n"); err != nil {
			return message, err
		}
		if _, err := reader.ReadLine(); err != io.EOF {
			return message, fmt.Errorf("expected the check to disconnect after AUTH: %v", err)
		}
		return message, nil
	}
	if _, err := fmt.Fprint(conn, "354 End data with dot\r\n"); err != nil {
		return message, err
	}
	data, err := reader.ReadDotBytes()
	if err != nil {
		return message, err
	}
	message.data = string(data)
	reply := "250 Accepted\r\n"
	if reject != nil {
		close(reached)
		select {
		case <-reject:
		case <-time.After(3 * time.Second):
			return message, fmt.Errorf("test did not release DATA response")
		}
		reply = "451 Temporary failure\r\n"
	}
	_, err = fmt.Fprint(conn, reply)
	return message, err
}

func assertFormMail(t *testing.T, messages <-chan formSMTPMessage, errs <-chan error, subject, body string) {
	t.Helper()
	select {
	case m := <-messages:
		if m.from != "MAIL FROM:<"+formsSender+">" || m.to != "RCPT TO:<"+formsEmail+">" {
			t.Fatalf("wrong SMTP envelope: %s %s", m.from, m.to)
		}
		msg, err := mail.ReadMessage(strings.NewReader(m.data))
		if err != nil {
			t.Fatal(err)
		}
		decoded, err := new(mime.WordDecoder).DecodeHeader(msg.Header.Get("Subject"))
		if err != nil || decoded != subject {
			t.Fatalf("subject = %q, want %q: %v", decoded, subject, err)
		}
		if msg.Header.Get("From") != formsSender || msg.Header.Get("To") != formsEmail || msg.Header.Get("Reply-To") != "" || msg.Header.Get("Bcc") != "" || msg.Header.Get("Content-Type") != "text/plain; charset=UTF-8" || msg.Header.Get("Content-Transfer-Encoding") != "quoted-printable" {
			t.Fatalf("wrong message headers: %v", msg.Header)
		}
		data, err := io.ReadAll(quotedprintable.NewReader(msg.Body))
		if err != nil || strings.TrimSuffix(string(data), "\n") != body {
			t.Fatalf("body = %q, want %q: %v", data, body, err)
		}
	case err := <-errs:
		t.Fatal(err)
	case <-time.After(time.Second):
		t.Fatal("SMTP did not receive the message")
	}
}

func TestFormsSMTPCheckWithDisabledSending(t *testing.T) {
	s, _, _, _, _ := formsFixture(t, formsArchive(t, formsHTML, formsManifest))
	formsErrorCode(t, s.CheckFormsMailSMTP(t.Context()), "smtp_not_configured")
	host, port, roots, sessions, errs := testFormSMTP(t, true, nil, nil)
	s.formsMailRootCAs = roots
	password := formsPassword
	saveTestFormsMail(t, s, host, port, false, &password, defaultFormsMailSubject, defaultFormsMailBody)
	if err := s.CheckFormsMailSMTP(t.Context()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-sessions:
	case err := <-errs:
		t.Fatal(err)
	case <-time.After(time.Second):
		t.Fatal("SMTP peer did not observe disconnect after authentication")
	}
	settings, err := s.GetFormsMailSettings(t.Context())
	if err != nil || settings.Enabled || !settings.PasswordSet {
		t.Fatalf("checking SMTP changed settings: %+v, %v", settings, err)
	}
}

func TestFormsSMTPDeliveryAndActiveBindings(t *testing.T) {
	manifest := strings.Replace(formsManifest, `"name":"phone"`, `"name":"phone","label":" Телефон "`, 1)
	archive := formsArchive(t, formsHTML, manifest)
	s, identity, site, grant, db := formsFixture(t, archive)
	clock := time.Now()
	s.mu.Lock()
	s.now = func() time.Time { return clock }
	s.mu.Unlock()
	reject, reached := make(chan struct{}), make(chan struct{})
	host, port, roots, messages, errs := testFormSMTP(t, false, reject, reached)
	s.formsMailRootCAs = roots
	password := formsPassword
	saveTestFormsMail(t, s, host, port, true, &password, defaultFormsMailSubject, defaultFormsMailBody)
	published, err := s.Publish(t.Context(), identity, site.ID, grant.UploadID, 0, "smtp", formsEmail)
	if err != nil {
		t.Fatal(err)
	}
	html, err := osReadSiteFile(t, s, published, "index.html")
	if err != nil {
		t.Fatal(err)
	}
	actions := formActions(t, html, site.URL, 2)
	alias := "http://forms.example.org:8081"
	addServingDomain(t, db, "forms-alias", site.ID, "forms.example.org", "active", "token")
	postForm(t, s, actions[0], "http://other.example.org:8081", urlEncoded, "phone=1", http.StatusForbidden)
	postForm(t, s, actions[0], "null", urlEncoded, "phone=1", http.StatusForbidden)
	postForm(t, s, actions[0]+"?phone=query-only", "", urlEncoded, "phone=&unknown=1", http.StatusBadRequest)
	postForm(t, s, actions[0], "", urlEncoded, "phone=%ZZ", http.StatusBadRequest)
	postForm(t, s, actions[0], "", urlEncoded, "phone=%FF", http.StatusBadRequest)
	postForm(t, s, actions[0], "", "application/json", `{"phone":"1"}`, http.StatusUnsupportedMediaType)
	postForm(t, s, actions[0], "", urlEncoded, "phone="+strings.Repeat("x", 32<<10), http.StatusRequestEntityTooLarge)
	for _, bad := range []string{site.URL + formActionPrefix, actions[0] + "/", actions[0] + "/more", actions[0][:len(actions[0])-1] + fmt.Sprintf("%%%02x", actions[0][len(actions[0])-1])} {
		postForm(t, s, bad, "", urlEncoded, "phone=1", http.StatusNotFound)
	}
	w := httptest.NewRecorder()
	s.SiteHandler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, actions[0], nil))
	if w.Code != http.StatusMethodNotAllowed || w.Header().Get("Allow") != "POST" {
		t.Fatalf("GET action: %d %v", w.Code, w.Header())
	}
	phone := url.Values{"phone": {"+7", "8"}}.Encode()
	w = postForm(t, s, actions[0], alias, urlEncoded+"; charset=UTF-8", phone, http.StatusOK)
	if w.Body.String() != "Заявка отправлена" || w.Header().Get("Access-Control-Allow-Origin") != alias || w.Header().Get("Vary") != "Origin" || w.Header().Get("Access-Control-Allow-Credentials") != "" {
		t.Fatalf("submission response: %q %v", w.Body.String(), w.Header())
	}
	assertFormMail(t, messages, errs, "Новая заявка — Booking", "Сайт: "+site.URL+"\nФорма: Booking\n\nТелефон: +7\nТелефон: 8")

	long := strings.Repeat("Проверка ", 16)
	saveTestFormsMail(t, s, host, port, true, nil, long+"{{form_title}}", "{{form_title}}\r\n{{fields}}\r\nИсточник: {{site_url}}")
	fields := url.Values{"message": {"Привет {{site_url}}\r\nBcc: forged@example.org"}, "recipient": {"forged@example.org"}, "subject": {"forged"}}.Encode()
	postForm(t, s, actions[1], "", urlEncoded, fields, http.StatusOK)
	assertFormMail(t, messages, errs, long+"Feedback", "Feedback\nmessage: Привет {{site_url}}\nBcc: forged@example.org\nИсточник: "+site.URL)

	// Hold the response to DATA while a GET and a publication switch complete.
	sent := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		r := httptest.NewRequest(http.MethodPost, actions[0], strings.NewReader(phone))
		r.Header.Set("Content-Type", urlEncoded)
		w := httptest.NewRecorder()
		s.SiteHandler().ServeHTTP(w, r)
		sent <- w
	}()
	defer func() {
		select {
		case <-reject:
		default:
			close(reject)
		}
	}()
	select {
	case <-reached:
	case err := <-errs:
		t.Fatal(err)
	case <-time.After(2 * time.Second):
		t.Fatal("SMTP did not reach DATA")
	}
	if got, err := osReadSiteFile(t, s, site, "index.html"); got != html || err != nil {
		t.Fatalf("GET with SMTP pending: %v", err)
	}
	update, err := s.CreateUpload(t.Context(), identity, site.ID, "zip", published.Generation)
	if err != nil {
		t.Fatal(err)
	}
	putFormsUpload(t, s, update, archive)
	newSite, err := s.Publish(t.Context(), identity, site.ID, update.UploadID, published.Generation, "replaced", formsEmail)
	if err != nil {
		t.Fatal(err)
	}
	postForm(t, s, actions[0], "", urlEncoded, phone, http.StatusNotFound)
	close(reject)
	w = <-sent
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "Попробуйте ещё раз") {
		t.Fatalf("SMTP 451: %d %q", w.Code, w.Body.String())
	}
	assertFormMail(t, messages, errs, long+"Booking", "Booking\nТелефон: +7\nТелефон: 8\nИсточник: "+site.URL)

	newHTML, err := osReadSiteFile(t, s, newSite, "index.html")
	if err != nil {
		t.Fatal(err)
	}
	currentAction := formActions(t, newHTML, newSite.URL, 2)[0]
	saveTestFormsMail(t, s, host, port, false, nil, defaultFormsMailSubject, defaultFormsMailBody)
	postForm(t, s, currentAction, "", urlEncoded, phone, http.StatusServiceUnavailable)
	postForm(t, s, currentAction, "", urlEncoded, phone, http.StatusServiceUnavailable)
	postForm(t, s, currentAction, "", urlEncoded, phone, http.StatusTooManyRequests)
	if err := s.Delete(t.Context(), identity.OwnerID, site.ID); err != nil {
		t.Fatal(err)
	}
	postForm(t, s, currentAction, "", urlEncoded, phone, http.StatusNotFound)
	select {
	case <-messages:
		t.Fatal("SMTP attempt repeated or sent after disablement")
	default:
	}
}

func TestFormMailLimitsAcrossSitesAndMinutes(t *testing.T) {
	var limits formMailLimits
	now := time.Unix(60, 0)
	for i := range 4 {
		if !limits.acquire(strconv.Itoa(i), now) {
			t.Fatal("first four submissions should proceed")
		}
	}
	if limits.acquire("other", now.Add(time.Minute)) {
		t.Fatal("minute change must not clear active submissions")
	}
	for range 4 {
		limits.release()
	}
	now = now.Add(time.Minute)
	for i := range 30 {
		if !limits.acquire(strconv.Itoa(i), now) {
			t.Fatalf("admission denied at %d", i)
		}
		limits.release()
	}
	if limits.acquire("another site", now) || !limits.acquire("another site", now.Add(time.Minute)) {
		t.Fatal("process limit should reset only at minute change")
	}
}

func TestFormsSMTPDoesNotAuthenticateBeforeTrustedTLS(t *testing.T) {
	for _, startTLS := range []bool{false, true} {
		name := "no STARTTLS"
		if startTLS {
			name = "untrusted certificate"
		}
		t.Run(name, func(t *testing.T) {
			// Use the fixture's self-signed certificate but intentionally do not add its root.
			tlsFixture := httptest.NewTLSServer(http.NotFoundHandler())
			defer tlsFixture.Close()
			l, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			server := make(chan error, 1)
			go func() {
				conn, err := l.Accept()
				if err != nil {
					server <- err
					return
				}
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(time.Second))
				reader := textproto.NewReader(bufio.NewReader(conn))
				_, _ = fmt.Fprint(conn, "220 test ESMTP\r\n")
				if line, err := reader.ReadLine(); err != nil || !strings.HasPrefix(line, "EHLO ") {
					server <- fmt.Errorf("expected EHLO: %v", err)
					return
				}
				if startTLS {
					_, _ = fmt.Fprint(conn, "250-test\r\n250-AUTH PLAIN\r\n250 STARTTLS\r\n")
					if line, err := reader.ReadLine(); err != nil || line != "STARTTLS" {
						server <- fmt.Errorf("expected STARTTLS before AUTH: %v", err)
						return
					}
					_, _ = fmt.Fprint(conn, "220 Ready for TLS\r\n")
					peer := tls.Server(conn, &tls.Config{Certificates: tlsFixture.TLS.Certificates})
					if err := peer.Handshake(); err == nil {
						server <- fmt.Errorf("client accepted an untrusted certificate")
						return
					}
				} else {
					_, _ = fmt.Fprint(conn, "250-test\r\n250 AUTH PLAIN\r\n")
					if _, err := reader.ReadLine(); err != io.EOF {
						server <- fmt.Errorf("expected client to disconnect without AUTH: %v", err)
						return
					}
				}
				server <- nil
			}()
			s, identity, site, grant, _ := formsFixture(t, formsArchive(t, formsHTML, formsManifest))
			password := formsPassword
			saveTestFormsMail(t, s, "127.0.0.1", l.Addr().(*net.TCPAddr).Port, true, &password, defaultFormsMailSubject, defaultFormsMailBody)
			site, err = s.Publish(t.Context(), identity, site.ID, grant.UploadID, 0, "tls-required", formsEmail)
			if err != nil {
				t.Fatal(err)
			}
			html, err := osReadSiteFile(t, s, site, "index.html")
			if err != nil {
				t.Fatal(err)
			}
			action := formActions(t, html, site.URL, 2)[0]
			postForm(t, s, action, "", urlEncoded, "phone=1", http.StatusServiceUnavailable)
			select {
			case err := <-server:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(time.Second):
				t.Fatal("SMTP peer did not observe client connection")
			}
		})
	}
}
