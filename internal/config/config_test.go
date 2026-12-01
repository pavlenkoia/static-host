package config

import (
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	env := func(k string) (string, bool) {
		v, ok := map[string]string{"STATIC_HOST_LISTEN": "invalid", "STATIC_HOST_BASE_DOMAIN": "EXAMPLE.TEST", "STATIC_HOST_DATA_DIR": "env", "STATIC_HOST_ADMIN_PASSWORD": "valid-admin-password"}[k]
		return v, ok
	}
	c, e := Parse([]string{"--listen=127.0.0.1:1234"}, env)
	if e != nil || c.PanelOrigin != "https://panel.example.test" || c.MCPOrigin != "https://mcp.example.test" || c.UploadOrigin != "https://upload.example.test" || c.SiteSuffix != "sites.example.test" || c.DataDir != "env" {
		t.Fatalf("%+v %v", c, e)
	}
	c, e = Parse([]string{"--listen=[::1]:42", "--base-domain="}, env)
	if e != nil || c.PanelOrigin != "http://[::1]:42" || c.UploadOrigin != c.PanelOrigin || c.SiteSuffix != "localhost:42" {
		t.Fatalf("%+v %v", c, e)
	}
	c, e = Parse([]string{"--listen=0.0.0.0:8081", "--base-domain="}, env)
	if e != nil || c.Listen != "0.0.0.0:8081" || c.PanelOrigin != "http://127.0.0.1:8081" || c.UploadOrigin != c.PanelOrigin || c.SiteSuffix != "localhost:8081" {
		t.Fatalf("%+v %v", c, e)
	}
	c, e = Parse([]string{"--listen=[::]:8081", "--base-domain="}, env)
	if e != nil || c.PanelOrigin != "http://[::1]:8081" {
		t.Fatalf("%+v %v", c, e)
	}
	c, e = Parse([]string{"--listen=0.0.0.0:8081", "--base-domain=", "--local-origin=http://192.0.2.10:8081"}, env)
	if e != nil || c.PanelOrigin != "http://192.0.2.10:8081" || c.MCPOrigin != c.PanelOrigin || c.UploadOrigin != c.PanelOrigin {
		t.Fatalf("%+v %v", c, e)
	}
	for _, origin := range []string{"https://192.0.2.10:8081", "http://192.0.2.10:9999", "http://192.0.2.10:8081/path", "http://user@192.0.2.10:8081", "http://0.0.0.0:8081", "http://localhost:8081"} {
		if _, e = Parse([]string{"--listen=0.0.0.0:8081", "--base-domain=", "--local-origin=" + origin}, env); e == nil {
			t.Errorf("accepted origin %q", origin)
		}
	}
	empty := func(string) (string, bool) { return "", false }
	for _, args := range [][]string{{"--listen=localhost:80"}, {"--listen=192.0.2.1:80"}, {"--listen=127.0.0.1:0"}, {"--data-dir="}, {"--base-domain=bad_domain.test"}, {"--base-domain=127.0.0.1"}, {"--base-domain=example.test."}} {
		if _, e := Parse(args, func(k string) (string, bool) {
			if k == "STATIC_HOST_ADMIN_PASSWORD" {
				return "valid-admin-password", true
			}
			return empty(k)
		}); e == nil {
			t.Errorf("accepted %v", args)
		}
	}
	for _, password := range []string{"", "short", string(make([]byte, 73))} {
		_, err := Parse(nil, func(k string) (string, bool) {
			if k == "STATIC_HOST_ADMIN_PASSWORD" {
				return password, true
			}
			return "", false
		})
		if err == nil || !strings.Contains(err.Error(), "STATIC_HOST_ADMIN_PASSWORD") {
			t.Errorf("accepted invalid admin password length %d", len(password))
		}
	}
	if _, err := Parse(nil, empty); err == nil || !strings.Contains(err.Error(), "STATIC_HOST_ADMIN_PASSWORD") {
		t.Fatal("missing admin password accepted")
	}
}

func TestDomainSettings(t *testing.T) {
	env := func(k string) (string, bool) {
		values := map[string]string{
			"STATIC_HOST_ADMIN_PASSWORD":        "valid-admin-password",
			"STATIC_HOST_BASE_DOMAIN":           "example.test",
			"STATIC_HOST_DOMAIN_INGRESS_IPS":    "1.1.1.1, 2606:4700:4700::1111",
			"STATIC_HOST_DOMAIN_RESERVED_HOSTS": " EXAMPLE.org.,bücher.example ",
		}
		v, ok := values[k]
		return v, ok
	}
	c, err := Parse(nil, env)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.DomainIngressIPs) != 2 || c.DomainIngressIPs[0].String() != "1.1.1.1" ||
		c.DomainIngressIPs[1].String() != "2606:4700:4700::1111" ||
		c.DomainReservedHosts[0] != "example.org" ||
		c.DomainReservedHosts[1] != "xn--bcher-kva.example" {
		t.Fatalf("unexpected domain settings: %+v", c)
	}

	c, err = Parse([]string{
		"--base-domain=", "--domain-ingress-ips=127.0.0.1,10.0.0.2",
		"--domain-reserved-hosts=Example.org.",
	}, func(k string) (string, bool) {
		if k == "STATIC_HOST_ADMIN_PASSWORD" {
			return "valid-admin-password", true
		}
		return "", false
	})
	if err != nil || len(c.DomainIngressIPs) != 2 || c.DomainReservedHosts[0] != "example.org" {
		t.Fatalf("local domain settings: %+v %v", c, err)
	}
}

func TestInvalidDomainSettings(t *testing.T) {
	for _, settings := range []map[string]string{
		{"STATIC_HOST_DOMAIN_INGRESS_IPS": "10.0.0.1"},
		{"STATIC_HOST_DOMAIN_INGRESS_IPS": "127.0.0.1"},
		{"STATIC_HOST_DOMAIN_INGRESS_IPS": "not-an-ip"},
		{"STATIC_HOST_DOMAIN_RESERVED_HOSTS": "https://example.org"},
		{"STATIC_HOST_DOMAIN_RESERVED_HOSTS": "example.org,,other.org"},
	} {
		_, err := Parse(nil, func(k string) (string, bool) {
			if k == "STATIC_HOST_ADMIN_PASSWORD" {
				return "valid-admin-password", true
			}
			if k == "STATIC_HOST_BASE_DOMAIN" {
				return "example.test", true
			}
			v, ok := settings[k]
			return v, ok
		})
		if err == nil {
			t.Errorf("accepted invalid domain settings %v", settings)
		}
	}
}

func TestFormsReceiverSettings(t *testing.T) {
	const urlKey = "STATIC_HOST_FORMS_RECEIVER_URL"
	const tokenKey = "STATIC_HOST_FORMS_RECEIVER_TOKEN"
	const valid = "https://receiver.example.net:443/private/register"
	for _, tc := range []struct{ url, token, errorKey string }{
		{},
		{valid, "separate-token", ""},
		{"https://[::1]:443/register", "separate-token", ""},
		{valid, "", tokenKey},
		{"", "separate-token", urlKey},
		{"http://receiver.example.net/private/register", "separate-token", urlKey},
		{"https://-receiver.example.net/private/register", "separate-token", urlKey},
		{"https://receiver.example.net:65536/private/register", "separate-token", urlKey},
		{"https://user@receiver.example.net/private/register", "separate-token", urlKey},
		{valid + "#", "separate-token", urlKey},
		{valid, "separate token", tokenKey},
	} {
		c, err := Parse(nil, func(key string) (string, bool) {
			v, ok := map[string]string{"STATIC_HOST_ADMIN_PASSWORD": "valid-admin-password", urlKey: tc.url, tokenKey: tc.token}[key]
			return v, ok
		})
		if tc.errorKey == "" {
			if err != nil || c.FormsReceiverURL != tc.url || c.FormsReceiverToken != tc.token {
				t.Fatalf("receiver settings not accepted: %v", err)
			}
		} else if err == nil || !strings.Contains(err.Error(), tc.errorKey) ||
			tc.url != "" && strings.Contains(err.Error(), tc.url) || tc.token != "" && strings.Contains(err.Error(), tc.token) {
			t.Errorf("expected redacted error for %s, got %v", tc.errorKey, err)
		}
	}
}
