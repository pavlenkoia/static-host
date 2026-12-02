package publication

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"io"
	"mime/quotedprintable"
	"net"
	"net/smtp"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

func (s *Service) sendFormMail(ctx context.Context, recipient, siteURL string, form siteForm, values url.Values) error {
	settings, err := loadFormsMailSettings(ctx, s.db)
	if err != nil || !settings.Enabled {
		return failure("service_unavailable")
	}
	return s.withFormsMailSMTP(ctx, settings, func(client *smtp.Client) error {
		return deliverFormMail(client, settings, recipient, siteURL, form, values)
	})
}

// CheckFormsMailSMTP authenticates with the saved settings without sending mail.
func (s *Service) CheckFormsMailSMTP(ctx context.Context) error {
	settings, err := loadFormsMailSettings(ctx, s.db)
	if err != nil {
		return failure("service_unavailable")
	}
	if settings.SMTPAddr == "" || len(settings.PasswordCiphertext) == 0 {
		return failure("smtp_not_configured")
	}
	return s.withFormsMailSMTP(ctx, settings, nil)
}

func (s *Service) withFormsMailSMTP(ctx context.Context, settings formsMailRecord, deliver func(*smtp.Client) error) error {
	password, err := s.decryptFormsMailPassword(settings)
	if err != nil {
		return failure("service_unavailable")
	}
	host, _, err := net.SplitHostPort(settings.SMTPAddr)
	if err != nil {
		return failure("service_unavailable")
	}

	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "tcp", settings.SMTPAddr)
	if err != nil {
		return failure("smtp_connect_failed")
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	deadline, _ := ctx.Deadline()
	if err = conn.SetDeadline(deadline); err != nil {
		return failure("smtp_connect_failed")
	}
	client, err := smtp.NewClient(conn, host)
	if err != nil {
		return failure("smtp_connect_failed")
	}
	if err = client.Hello("localhost"); err != nil {
		return failure("smtp_connect_failed")
	}
	if supported, _ := client.Extension("STARTTLS"); !supported {
		return failure("smtp_starttls_failed")
	}
	if err = client.StartTLS(&tls.Config{ServerName: host, MinVersion: tls.VersionTLS12, RootCAs: s.formsMailRootCAs}); err != nil {
		return failure("smtp_starttls_failed")
	}
	if err = client.Auth(smtp.PlainAuth("", settings.Username, password, host)); err != nil {
		return failure("smtp_auth_failed")
	}
	if deliver != nil {
		return deliver(client)
	}
	return nil
}

func deliverFormMail(client *smtp.Client, settings formsMailRecord, recipient, siteURL string, form siteForm, values url.Values) error {
	unavailable := failure("service_unavailable")
	if err := client.Mail(settings.Username); err != nil {
		return unavailable
	}
	if err := client.Rcpt(recipient); err != nil {
		return unavailable
	}
	data, err := client.Data()
	if err != nil {
		return unavailable
	}
	if err = writeFormMail(data, settings, recipient, siteURL, form, values); err != nil {
		return unavailable
	}
	// Closing DATA waits for SMTP acceptance. A later connection error must not turn acceptance into failure.
	if err = data.Close(); err != nil {
		return unavailable
	}
	return nil
}

var mailLineEndings = strings.NewReplacer("\r\n", "\r\n", "\r", "\r\n", "\n", "\r\n")

func writeFormMail(w io.Writer, settings formsMailRecord, recipient, siteURL string, form siteForm, values url.Values) error {
	title := foldFormMailLine(form.Title, 120)
	subject := foldFormMailLine(renderFormsMailTemplate(settings.SubjectTemplate, title, siteURL, ""), 240)
	var headers strings.Builder
	headers.WriteString("From: " + settings.Username + "\r\nTo: " + recipient + "\r\nSubject: ")
	writeFormMailSubject(&headers, subject)
	headers.WriteString("\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=UTF-8\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n")
	if _, err := io.WriteString(w, headers.String()); err != nil {
		return err
	}

	var fields strings.Builder
	for _, field := range form.Fields {
		label := strings.TrimSpace(field.Label)
		if label == "" {
			label = field.Name
		}
		for _, value := range values[field.Name] {
			if fields.Len() != 0 {
				fields.WriteByte('\n')
			}
			fields.WriteString(label)
			fields.WriteString(": ")
			fields.WriteString(value)
		}
	}
	body := renderFormsMailTemplate(settings.BodyTemplate, form.Title, siteURL, fields.String())
	encoded := quotedprintable.NewWriter(w)
	if _, err := mailLineEndings.WriteString(encoded, body); err != nil {
		return err
	}
	return encoded.Close()
}

func foldFormMailLine(value string, limit int) string {
	var line strings.Builder
	space := false
	for _, r := range value {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			space = line.Len() > 0
			continue
		}
		if space && limit > 1 {
			line.WriteByte(' ')
			limit--
		}
		line.WriteRune(r)
		limit--
		if limit == 0 {
			break
		}
		space = false
	}
	return line.String()
}

func writeFormMailSubject(out *strings.Builder, subject string) {
	// 42 UTF-8 bytes encode to 56 Base64 bytes. Even the first encoded word
	// with the Subject prefix fits within the recommended 78-column line.
	for len(subject) > 0 {
		split := min(len(subject), 42)
		for split < len(subject) && !utf8.RuneStart(subject[split]) {
			split--
		}
		out.WriteString("=?UTF-8?B?")
		out.WriteString(base64.StdEncoding.EncodeToString([]byte(subject[:split])))
		out.WriteString("?=")
		subject = subject[split:]
		if subject != "" {
			out.WriteString("\r\n ")
		}
	}
}
