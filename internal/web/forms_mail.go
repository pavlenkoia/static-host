package web

import (
	"errors"
	"net/http"
	"net/netip"
	"net/url"

	"static-host/internal/publication"
)

func (s *Server) formsMail(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodPut {
		jsonError(w, http.StatusMethodNotAllowed, "method_not_allowed")
		return
	}
	if _, ok := s.require(w, r, r.Method == http.MethodPut); !ok {
		return
	}
	if r.Method == http.MethodGet {
		settings, err := s.Publications.GetFormsMailSettings(r.Context())
		if err != nil {
			formsMailAPIError(w, err)
			return
		}
		jsonReply(w, http.StatusOK, settings)
		return
	}
	var input publication.FormsMailSettingsInput
	if !decodeLimited(w, r, &input, 64<<10) {
		return
	}
	if input.Password != nil && *input.Password != "" && !secureFormsMailOrigin(s.Origin) {
		jsonError(w, http.StatusForbidden, "https_required")
		return
	}
	settings, err := s.Publications.SaveFormsMailSettings(r.Context(), input)
	if err != nil {
		formsMailAPIError(w, err)
		return
	}
	jsonReply(w, http.StatusOK, settings)
}

func (s *Server) checkFormsMail(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		jsonError(w, http.StatusMethodNotAllowed, "method_not_allowed")
		return
	}
	if _, ok := s.require(w, r, true); !ok || !emptyBody(w, r) {
		return
	}
	err := s.Publications.CheckFormsMailSMTP(r.Context())
	if err == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	var e *publication.Error
	if errors.As(err, &e) {
		switch e.Code {
		case "smtp_not_configured":
			jsonError(w, http.StatusConflict, e.Code)
			return
		case "smtp_connect_failed", "smtp_starttls_failed", "smtp_auth_failed":
			jsonError(w, http.StatusBadGateway, e.Code)
			return
		}
	}
	jsonError(w, http.StatusServiceUnavailable, "service_unavailable")
}

func secureFormsMailOrigin(origin string) bool {
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	if u.Scheme != "http" {
		return false
	}
	ip, err := netip.ParseAddr(u.Hostname())
	return err == nil && ip.IsLoopback()
}

func formsMailAPIError(w http.ResponseWriter, err error) {
	var e *publication.Error
	if errors.As(err, &e) {
		switch e.Code {
		case "invalid_mail_settings", "invalid_mail_template", "smtp_password_required":
			jsonError(w, http.StatusBadRequest, e.Code)
			return
		}
	}
	jsonError(w, http.StatusServiceUnavailable, "service_unavailable")
}
