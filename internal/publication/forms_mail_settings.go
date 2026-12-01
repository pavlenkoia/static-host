package publication

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"io"
	"net"
	"net/mail"
	"net/netip"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"static-host/internal/domainname"
)

const (
	defaultFormsMailSubject = "Новая заявка — {{form_title}}"
	defaultFormsMailBody    = "Сайт: {{site_url}}\nФорма: {{form_title}}\n\n{{fields}}"
	formsMailAAD            = "static-host/forms-smtp-password/v1\x00"
)

type FormsMailSettings struct {
	Enabled         bool   `json:"enabled"`
	Host            string `json:"host"`
	Port            int    `json:"port"`
	Username        string `json:"username"`
	PasswordSet     bool   `json:"password_set"`
	SubjectTemplate string `json:"subject_template"`
	BodyTemplate    string `json:"body_template"`
}

type FormsMailSettingsInput struct {
	Enabled         *bool   `json:"enabled"`
	Host            string  `json:"host"`
	Port            int     `json:"port"`
	Username        string  `json:"username"`
	Password        *string `json:"password"`
	SubjectTemplate string  `json:"subject_template"`
	BodyTemplate    string  `json:"body_template"`
}

type formsMailRecord struct {
	Enabled            bool
	SMTPAddr           string
	Username           string
	PasswordCiphertext []byte
	SubjectTemplate    string
	BodyTemplate       string
}

type formsMailQuerier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func loadFormsMailSettings(ctx context.Context, q formsMailQuerier) (formsMailRecord, error) {
	r := formsMailRecord{SubjectTemplate: defaultFormsMailSubject, BodyTemplate: defaultFormsMailBody}
	err := q.QueryRowContext(ctx, `SELECT enabled, smtp_addr, smtp_username, smtp_password_ciphertext, subject_template, body_template FROM forms_mail_settings WHERE id=1`).Scan(&r.Enabled, &r.SMTPAddr, &r.Username, &r.PasswordCiphertext, &r.SubjectTemplate, &r.BodyTemplate)
	if errors.Is(err, sql.ErrNoRows) {
		return r, nil
	}
	return r, err
}

func (r formsMailRecord) settings() (FormsMailSettings, error) {
	v := FormsMailSettings{Enabled: r.Enabled, Port: 587, Username: r.Username, PasswordSet: len(r.PasswordCiphertext) > 0, SubjectTemplate: r.SubjectTemplate, BodyTemplate: r.BodyTemplate}
	if r.SMTPAddr != "" {
		host, port, err := net.SplitHostPort(r.SMTPAddr)
		if err != nil {
			return v, err
		}
		v.Host = host
		v.Port, err = strconv.Atoi(port)
		if err != nil {
			return v, err
		}
	}
	return v, nil
}

func (s *Service) GetFormsMailSettings(ctx context.Context) (FormsMailSettings, error) {
	r, err := loadFormsMailSettings(ctx, s.db)
	if err != nil {
		return FormsMailSettings{}, failure("service_unavailable")
	}
	v, err := r.settings()
	if err != nil {
		return FormsMailSettings{}, failure("service_unavailable")
	}
	return v, nil
}

func validFormsMailTemplate(value string, body bool) bool {
	if value == "" || !utf8.ValidString(value) {
		return false
	}
	if body {
		if len(value) > 8192 {
			return false
		}
	} else if strings.TrimSpace(value) == "" || utf8.RuneCountInString(value) > 200 {
		return false
	}
	for _, r := range value {
		if unicode.IsControl(r) && !(body && (r == '\n' || r == '\t')) || !body && unicode.In(r, unicode.Zl, unicode.Zp) {
			return false
		}
	}
	fields := 0
	for len(value) > 0 {
		i := strings.IndexAny(value, "{}")
		if i < 0 {
			break
		}
		value = value[i:]
		if strings.HasPrefix(value, "{{") {
			end := strings.Index(value[2:], "}}")
			if end < 0 {
				return false
			}
			token := value[2 : 2+end]
			switch token {
			case "form_title", "site_url":
			case "fields":
				if !body {
					return false
				}
				fields++
			default:
				return false
			}
			value = value[2+end+2:]
		} else if strings.HasPrefix(value, "}}") {
			return false
		} else {
			value = value[1:]
		}
	}
	return !body || fields == 1
}

func renderFormsMailTemplate(template, formTitle, siteURL, fields string) string {
	return strings.NewReplacer("{{form_title}}", formTitle, "{{site_url}}", siteURL, "{{fields}}", fields).Replace(template)
}

func formsMailPasswordAAD(r formsMailRecord) []byte {
	return []byte(formsMailAAD + r.SMTPAddr + "\x00" + r.Username)
}

func (s *Service) decryptFormsMailPassword(r formsMailRecord) (string, error) {
	c := s.formsMailCipher
	if c == nil || len(r.PasswordCiphertext) < c.NonceSize()+c.Overhead() {
		return "", failure("service_unavailable")
	}
	plaintext, err := c.Open(nil, r.PasswordCiphertext[:c.NonceSize()], r.PasswordCiphertext[c.NonceSize():], formsMailPasswordAAD(r))
	if err != nil {
		return "", failure("service_unavailable")
	}
	return string(plaintext), nil
}

func (s *Service) SaveFormsMailSettings(ctx context.Context, input FormsMailSettingsInput) (FormsMailSettings, error) {
	invalid := func() (FormsMailSettings, error) { return FormsMailSettings{}, failure("invalid_mail_settings") }
	if input.Enabled == nil || input.Port < 1 || input.Port > 65535 {
		return invalid()
	}
	host, username := strings.TrimSpace(input.Host), strings.TrimSpace(input.Username)
	if host != "" {
		if ip, err := netip.ParseAddr(host); err == nil {
			if ip.Zone() != "" {
				return invalid()
			}
			host = ip.String()
		} else {
			var err error
			host, err = domainname.Normalize(host)
			if err != nil {
				return invalid()
			}
		}
	}
	if username != "" {
		if len(username) > 254 || !strings.Contains(username, "@") {
			return invalid()
		}
		for _, c := range username {
			if c > 127 || unicode.IsSpace(c) || unicode.IsControl(c) {
				return invalid()
			}
		}
		a, err := mail.ParseAddress(username)
		if err != nil || a.Name != "" || a.Address != username {
			return invalid()
		}
	}
	password := ""
	if input.Password != nil {
		password = *input.Password
	}
	if len(password) > 1024 || strings.ContainsAny(password, "\x00\r\n") {
		return invalid()
	}
	body := strings.ReplaceAll(input.BodyTemplate, "\r\n", "\n")
	if !validFormsMailTemplate(input.SubjectTemplate, false) || !validFormsMailTemplate(body, true) {
		return FormsMailSettings{}, failure("invalid_mail_template")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return FormsMailSettings{}, failure("service_unavailable")
	}
	defer tx.Rollback()
	old, err := loadFormsMailSettings(ctx, tx)
	if err != nil {
		return FormsMailSettings{}, failure("service_unavailable")
	}
	if (host == "") != (username == "") {
		return invalid()
	}
	if host == "" && (*input.Enabled || old.SMTPAddr != "" || password != "") {
		return invalid()
	}
	addr := ""
	if host != "" {
		addr = net.JoinHostPort(host, strconv.Itoa(input.Port))
	}
	r := formsMailRecord{Enabled: *input.Enabled, SMTPAddr: addr, Username: username, PasswordCiphertext: old.PasswordCiphertext, SubjectTemplate: input.SubjectTemplate, BodyTemplate: body}
	if addr != "" && password == "" && (old.SMTPAddr != addr || old.Username != username || len(old.PasswordCiphertext) == 0) {
		return FormsMailSettings{}, failure("smtp_password_required")
	}
	if addr != "" && s.formsMailCipher == nil {
		return FormsMailSettings{}, failure("service_unavailable")
	}
	if password != "" {
		c := s.formsMailCipher
		nonce := make([]byte, c.NonceSize())
		if _, err = io.ReadFull(rand.Reader, nonce); err != nil {
			return FormsMailSettings{}, failure("service_unavailable")
		}
		r.PasswordCiphertext = c.Seal(nonce, nonce, []byte(password), formsMailPasswordAAD(r))
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO forms_mail_settings(id, enabled, smtp_addr, smtp_username, smtp_password_ciphertext, subject_template, body_template) VALUES(1,?,?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET enabled=excluded.enabled, smtp_addr=excluded.smtp_addr, smtp_username=excluded.smtp_username, smtp_password_ciphertext=excluded.smtp_password_ciphertext, subject_template=excluded.subject_template, body_template=excluded.body_template`, r.Enabled, r.SMTPAddr, r.Username, r.PasswordCiphertext, r.SubjectTemplate, r.BodyTemplate)
	if err != nil {
		return FormsMailSettings{}, failure("service_unavailable")
	}
	if err = tx.Commit(); err != nil {
		return FormsMailSettings{}, failure("service_unavailable")
	}
	v, err := r.settings()
	if err != nil {
		return FormsMailSettings{}, failure("service_unavailable")
	}
	return v, nil
}
