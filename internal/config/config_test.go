package config

import (
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDefaults(t *testing.T) {
	c, err := parse(map[string]string{"SMTP_HOST": "smtp.example.com"})
	if err != nil {
		t.Fatal(err)
	}
	if c.ListenPort != 2500 || c.Upstream() != "smtp.example.com:587" || !c.TLS || !c.StartTLS || !c.CheckCert ||
		c.Auth != "off" || c.MaxMessageSize != 25<<20 || c.Database() != "/data/queue.db" ||
		c.Notify() != nil || c.Return() != "" || len(c.Warnings) != 0 {
		t.Errorf("unexpected defaults: %+v", c)
	}
	for ip, want := range map[string]bool{
		"127.0.0.1": true, "172.17.0.1": true, "::ffff:192.168.1.5": true, "fe80::1%eth0": true,
		"8.8.8.8": false, "172.32.0.1": false, "2001:db8::1": false,
	} {
		if got := c.Allowed(netip.MustParseAddr(ip)); got != want {
			t.Errorf("Allowed(%s) = %v, want %v", ip, got, want)
		}
	}
}

func TestPort(t *testing.T) {
	for _, tc := range []struct{ tls, starttls, port, want string }{
		{"on", "on", "", "h:587"},
		{"on", "off", "", "h:465"},
		{"off", "off", "", "h:587"},
		{"off", "on", "25", "h:25"},
	} {
		vars := map[string]string{"SMTP_HOST": "h", "SMTP_TLS": tc.tls, "SMTP_STARTTLS": tc.starttls}
		if tc.port != "" {
			vars["SMTP_PORT"] = tc.port
		}
		c, err := parse(vars)
		if err != nil {
			t.Fatal(err)
		}
		if c.Upstream() != tc.want {
			t.Errorf("%+v: got %s", tc, c.Upstream())
		}
	}
}

func TestSecretFiles(t *testing.T) {
	file := filepath.Join(t.TempDir(), "password")
	if err := os.WriteFile(file, []byte("p@ss word\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	vars := map[string]string{"SMTP_HOST": "h", "SMTP_TLS": "on", "SMTP_AUTH": "on", "SMTP_USER": "u", "SMTP_PASSWORD_FILE": file}
	c, err := parse(vars)
	if err != nil {
		t.Fatal(err)
	}
	if c.Password != "p@ss word" {
		t.Errorf("password = %q", c.Password)
	}
	vars["SMTP_PASSWORD"] = "other"
	if _, err := parse(vars); err == nil || !strings.Contains(err.Error(), "both set") {
		t.Errorf("err = %v", err)
	}
}

func TestEmptyVariableIsUnset(t *testing.T) {
	t.Setenv("SMTP_HOST", "h")
	t.Setenv("SMTP_PORT", "")
	t.Setenv("SMTP_TLS", "")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.Port != 587 || !c.TLS {
		t.Errorf("port = %d, tls = %v", c.Port, c.TLS)
	}
}

func TestInvalid(t *testing.T) {
	for want, vars := range map[string]map[string]string{
		"SMTP_HOST is required":        {"SMTP_HOST": ""},
		"requires SMTP_TLS=on":         {"SMTP_TLS": "off", "SMTP_AUTH": "on", "SMTP_USER": "u", "SMTP_PASSWORD": "p"},
		"requires SMTP_USER":           {"SMTP_AUTH": "on"},
		"SMTP_AUTH=cram-md5 is not":    {"SMTP_AUTH": "cram-md5"},
		"SMTP_FROM=%U@%H: msmtp":       {"SMTP_FROM": "%U@%H"},
		"BOUNCE_TO=Bob <b@x.fr>":       {"BOUNCE_TO": "Bob <b@x.fr>"},
		"OVERRIDE=off requires":        {"SMTP_ALLOW_FROM_OVERRIDE": "off"},
		"use on or off":                {"SMTP_TLS": "maybe"},
		"is not a network":             {"ALLOWED_NETWORKS": "10.0.0.0/8,lan"},
		"SMTP_SET_FROM_HEADER=x":       {"SMTP_SET_FROM_HEADER": "x"},
		"never cannot be combined":     {"SMTP_DSN_NOTIFY": "never,failure"},
		"MAX_MESSAGE_SIZE":             {"MAX_MESSAGE_SIZE": "0"},
		"QUEUE_WORKERS must be":        {"QUEUE_WORKERS": "0"},
		"QUEUE_MAX_AGE must be":        {"QUEUE_MAX_AGE": "-1h"},
		"SMTP_DSN_RETURN=all is not":   {"SMTP_DSN_RETURN": "all"},
		"SMTP_DOMAIN must not contain": {"SMTP_DOMAIN": "a b"},
	} {
		if _, ok := vars["SMTP_HOST"]; !ok {
			vars["SMTP_HOST"] = "h"
		}
		if _, err := parse(vars); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v: err = %v, want %q", vars, err, want)
		}
	}
}

func TestOptions(t *testing.T) {
	c, err := parse(map[string]string{
		"SMTP_HOST": "h", "SMTP_DSN_NOTIFY": "failure, delay", "SMTP_DSN_RETURN": "headers",
		"ALLOWED_NETWORKS": "203.0.113.7, 2001:db8::/32", "SMTP_FROM": "relay@example.com", "PUID": "1000",
	})
	if err != nil {
		t.Fatal(err)
	}
	if n := c.Notify(); len(n) != 2 || n[0] != "FAILURE" || n[1] != "DELAY" || c.Return() != "HDRS" {
		t.Errorf("dsn = %v %v", n, c.Return())
	}
	if !c.Allowed(netip.MustParseAddr("203.0.113.7")) || c.Allowed(netip.MustParseAddr("203.0.113.8")) || c.Allowed(netip.MustParseAddr("127.0.0.1")) {
		t.Error("ALLOWED_NETWORKS is not applied")
	}
	if len(c.Warnings) != 1 {
		t.Errorf("warnings = %v", c.Warnings)
	}
}
