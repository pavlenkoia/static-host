package publication

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// formMailLimits protects admission independently of site publication locks.
type formMailLimits struct {
	mu     sync.Mutex
	minute int64
	counts map[string]int
	total  int
	active int
}

func (l *formMailLimits) acquire(siteID string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	minute := now.Unix() / 60
	if l.counts == nil || l.minute != minute {
		l.minute = minute
		l.counts = make(map[string]int)
		l.total = 0
	}
	if l.active >= 4 || l.total >= 30 || l.counts[siteID] >= 5 {
		return false
	}
	l.active++
	l.total++
	l.counts[siteID]++
	return true
}

func (l *formMailLimits) release() {
	l.mu.Lock()
	l.active--
	l.mu.Unlock()
}

func (s *Service) serveFormSubmission(w http.ResponseWriter, r *http.Request, host, siteID, token string) {
	lock := s.siteLock(siteID)
	lock.RLock()
	var slug, recipient, schema string
	err := s.db.QueryRowContext(r.Context(), `SELECT s.slug, a.recipient_email, a.schema_json
		FROM site_form_actions a JOIN sites s ON s.id=a.site_id
		WHERE a.token=? AND a.site_id=? AND s.current_dir=a.content_dir AND s.deleted_at IS NULL`, token, siteID).Scan(&slug, &recipient, &schema)
	if err == nil {
		var allowed bool
		allowed, err = s.formHostOwned(r.Context(), host, siteID, slug)
		if err == nil && !allowed {
			err = sql.ErrNoRows
		}
	}
	origin := ""
	originDenied := false
	if err == nil {
		origins := r.Header.Values("Origin")
		if len(origins) > 0 {
			if len(origins) != 1 {
				originDenied = true
			} else {
				origin = origins[0]
				var allowed bool
				allowed, err = s.formOriginOwned(r.Context(), origin, siteID, slug)
				originDenied = err == nil && !allowed
			}
		}
	}
	lock.RUnlock()
	if errors.Is(err, sql.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
		return
	}
	var form siteForm
	if err := json.Unmarshal([]byte(schema), &form); err != nil || !validSiteForm(form) {
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
		return
	}
	if originDenied {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	if origin != "" {
		w.Header().Add("Vary", "Origin")
		w.Header().Set("Access-Control-Allow-Origin", origin)
	}
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != urlEncoded {
		http.Error(w, "Unsupported media type", http.StatusUnsupportedMediaType)
		return
	}
	controller := http.NewResponseController(w)
	_ = controller.SetReadDeadline(time.Now().Add(10 * time.Second))
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 32<<10))
	_ = controller.SetReadDeadline(time.Time{})
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			http.Error(w, "Request too large", http.StatusRequestEntityTooLarge)
		} else {
			http.Error(w, "Bad request", http.StatusBadRequest)
		}
		return
	}
	values, err := url.ParseQuery(string(body))
	if err != nil {
		http.Error(w, "Bad request", http.StatusBadRequest)
		return
	}
	anyValue := false
	for _, field := range form.Fields {
		present := false
		for _, value := range values[field.Name] {
			if !utf8.ValidString(value) {
				http.Error(w, "Bad request", http.StatusBadRequest)
				return
			}
			if value != "" {
				present = true
				anyValue = true
			}
		}
		if *field.Required && !present {
			http.Error(w, "Bad request", http.StatusBadRequest)
			return
		}
	}
	if !anyValue {
		http.Error(w, "Bad request", http.StatusBadRequest)
		return
	}
	if !s.formsMailLimits.acquire(siteID, s.now()) {
		http.Error(w, "Too many requests", http.StatusTooManyRequests)
		return
	}
	defer s.formsMailLimits.release()
	if err := s.sendFormMail(r.Context(), recipient, s.siteURL(slug), form, values); err != nil {
		http.Error(w, "Не удалось отправить заявку. Попробуйте ещё раз.", http.StatusServiceUnavailable)
		return
	}
	_, _ = w.Write([]byte("Заявка отправлена"))
}

func (s *Service) formHostOwned(ctx context.Context, host, siteID, slug string) (bool, error) {
	for _, alias := range []string{slug, siteID} {
		u, err := url.Parse(s.siteURL(alias))
		if err == nil && strings.EqualFold(host, u.Hostname()) {
			return true, nil
		}
	}
	var found int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM domains WHERE hostname=? AND site_id=? AND state='active' AND claimed_at IS NOT NULL AND dns_checked_at IS NOT NULL`, host, siteID).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func (s *Service) formOriginOwned(ctx context.Context, origin, siteID, slug string) (bool, error) {
	u, err := url.Parse(origin)
	if err != nil || u.User != nil || u.Host == "" || u.Path != "" || strings.ContainsAny(origin, "?#") || u.Opaque != "" {
		return false, nil
	}
	site, err := url.Parse(s.siteURL(slug))
	if err != nil || u.Scheme != site.Scheme {
		return false, nil
	}
	port := u.Port()
	if port != site.Port() && !(u.Scheme == "https" && port == "443" && site.Port() == "") {
		return false, nil
	}
	host, ok := siteRequestHost(u.Host, s.options.Local, siteListenerPort(s.options.SiteSuffix))
	if !ok {
		return false, nil
	}
	return s.formHostOwned(ctx, host, siteID, slug)
}
