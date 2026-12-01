package publication

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"static-host/internal/domainname"
)

const formsReceiverResponseLimit = 1 << 20

var formsReceiverHTTPClient = &http.Client{
	Timeout: 5 * time.Second,
	CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

type formsRegistration struct {
	Version        int        `json:"version"`
	SiteID         string     `json:"siteId"`
	UploadID       string     `json:"uploadId"`
	SiteOrigin     string     `json:"siteOrigin"`
	RecipientEmail string     `json:"recipientEmail"`
	Forms          []siteForm `json:"forms"`
}

func (s *Service) registerSiteForms(ctx context.Context, site Site, uploadID, email string, forms []siteForm) (map[string]string, error) {
	if s.options.FormsReceiverURL == "" || s.options.FormsReceiverToken == "" {
		return nil, failure("forms_receiver_not_configured")
	}
	payload := formsRegistration{
		Version:        1,
		SiteID:         site.ID,
		UploadID:       uploadID,
		SiteOrigin:     site.URL,
		RecipientEmail: email,
		Forms:          forms,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, failure("forms_receiver_failed")
	}
	digest := sha256.Sum256(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.options.FormsReceiverURL, bytes.NewReader(body))
	if err != nil {
		return nil, failure("forms_receiver_failed")
	}
	// A replay is initiated by the caller; do not let Transport resend this POST.
	req.GetBody = nil
	req.Header.Set("Authorization", "Bearer "+s.options.FormsReceiverToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Idempotency-Key", hex.EncodeToString(digest[:]))
	client := *formsReceiverHTTPClient
	if s.formsReceiverTransport != nil {
		client.Transport = s.formsReceiverTransport
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, failure("forms_receiver_failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, failure("forms_receiver_failed")
	}
	responseBody, err := io.ReadAll(io.LimitReader(resp.Body, formsReceiverResponseLimit+1))
	if err != nil || len(responseBody) > formsReceiverResponseLimit {
		return nil, failure("forms_receiver_failed")
	}
	actions, err := decodeFormsReceiverActions(responseBody)
	if err != nil || !validFormsReceiverActions(actions, forms, email) {
		return nil, failure("forms_receiver_failed")
	}
	return actions, nil
}

func decodeFormsReceiverActions(body []byte) (map[string]string, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return nil, errors.New("invalid receiver response")
	}
	var actions map[string]string
	seenActions := false
	for dec.More() {
		tok, err = dec.Token()
		if err != nil {
			return nil, errors.New("invalid receiver response")
		}
		key, ok := tok.(string)
		if !ok || key != "actions" || seenActions {
			return nil, errors.New("invalid receiver response")
		}
		seenActions = true
		tok, err = dec.Token()
		if err != nil || tok != json.Delim('{') {
			return nil, errors.New("invalid receiver response")
		}
		actions = make(map[string]string)
		for dec.More() {
			tok, err = dec.Token()
			if err != nil {
				return nil, errors.New("invalid receiver response")
			}
			id, ok := tok.(string)
			if !ok {
				return nil, errors.New("invalid receiver response")
			}
			if _, exists := actions[id]; exists {
				return nil, errors.New("invalid receiver response")
			}
			var action string
			if err := dec.Decode(&action); err != nil {
				return nil, errors.New("invalid receiver response")
			}
			actions[id] = action
		}
		if _, err := dec.Token(); err != nil {
			return nil, errors.New("invalid receiver response")
		}
	}
	if _, err := dec.Token(); err != nil || !seenActions {
		return nil, errors.New("invalid receiver response")
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, errors.New("invalid receiver response")
	}
	return actions, nil
}

func validFormsReceiverActions(actions map[string]string, forms []siteForm, email string) bool {
	if actions == nil || len(actions) != len(forms) {
		return false
	}
	seenURLs := make(map[string]struct{}, len(actions))
	for _, form := range forms {
		action, ok := actions[form.ID]
		if !ok || !validFormsReceiverAction(action, email) {
			return false
		}
		if _, exists := seenURLs[action]; exists {
			return false
		}
		seenURLs[action] = struct{}{}
	}
	return true
}

func validFormsReceiverAction(raw, email string) bool {
	if len(raw) == 0 || len(raw) > 2048 {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Opaque != "" ||
		u.User != nil || strings.Contains(raw, "#") || u.Hostname() == "" {
		return false
	}
	host := u.Hostname()
	name, err := domainname.Normalize(host)
	if err != nil || strings.HasSuffix(name, ".localhost") || strings.HasSuffix(name, ".local") ||
		name == "home.arpa" || strings.HasSuffix(name, ".home.arpa") || strings.ContainsAny(u.Host, "[]") {
		return false
	}
	// Browsers interpret non-canonical IPv4 spellings such as 127.1 as IPs.
	last := name[strings.LastIndexByte(name, '.')+1:]
	if strings.Trim(last, "0123456789") == "" ||
		strings.HasPrefix(last, "0x") && strings.Trim(last[2:], "0123456789abcdef") == "" {
		return false
	}
	if p := u.Port(); p != "" {
		port, err := strconv.Atoi(p)
		if err != nil || port < 1 || port > 65535 {
			return false
		}
	} else if strings.HasSuffix(u.Host, ":") {
		return false
	}
	decoded, err := url.PathUnescape(raw)
	if err != nil || strings.Contains(strings.ToLower(decoded), strings.ToLower(email)) {
		return false
	}
	return true
}
