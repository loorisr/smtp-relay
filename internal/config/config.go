// Package config loads the relay configuration from environment variables. The
// names and defaults follow the loorisr/msmtpd-docker and loorisr/OpenSMTPD-docker
// images. TLS, which they disagree on, is on by default.
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/mail"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/caarlos0/env/v11"
	"github.com/docker/go-units"
	"github.com/emersion/go-smtp"
)

// Paths is the part of the configuration the command line client needs too.
type Paths struct {
	DataDir string `env:"DATA_DIR" envDefault:"/data"`
}

func (p Paths) Database() string { return filepath.Join(p.DataDir, "queue.db") }
func (p Paths) Socket() string   { return filepath.Join(p.DataDir, "smtp-relay.sock") }

type Config struct {
	Paths

	// Incoming side.
	ListenPort      uint16     `env:"LISTEN_PORT" envDefault:"2500"`
	AllowedNetworks []Network  `env:"ALLOWED_NETWORKS" envDefault:"127.0.0.0/8,10.0.0.0/8,172.16.0.0/12,192.168.0.0/16,::1/128,fc00::/7,fe80::/10"`
	MaxMessageSize  ByteSize   `env:"MAX_MESSAGE_SIZE" envDefault:"25M"`
	LogLevel        slog.Level `env:"LOG_LEVEL" envDefault:"info"`

	// Upstream server.
	Host         string `env:"SMTP_HOST"`
	Port         uint16 `env:"SMTP_PORT"`
	TLS          Switch `env:"SMTP_TLS" envDefault:"on"`
	StartTLS     Switch `env:"SMTP_STARTTLS" envDefault:"on"`
	CheckCert    Switch `env:"SMTP_TLS_CHECKCERT" envDefault:"on"`
	Auth         string `env:"SMTP_AUTH" envDefault:"off"`
	User         string `env:"SMTP_USER"`
	UserFile     string `env:"SMTP_USER_FILE,file"`
	Password     string `env:"SMTP_PASSWORD"`
	PasswordFile string `env:"SMTP_PASSWORD_FILE,file"`
	Domain       string `env:"SMTP_DOMAIN" envDefault:"localhost"`

	// Envelope and headers.
	From                  string   `env:"SMTP_FROM"`
	FromFullName          string   `env:"SMTP_FROM_FULL_NAME"`
	AllowFromOverride     Switch   `env:"SMTP_ALLOW_FROM_OVERRIDE" envDefault:"on"`
	SetFromHeader         string   `env:"SMTP_SET_FROM_HEADER" envDefault:"auto"`
	SetDateHeader         string   `env:"SMTP_SET_DATE_HEADER" envDefault:"auto"`
	RemoveBccHeaders      Switch   `env:"SMTP_REMOVE_BCC_HEADERS" envDefault:"on"`
	UndisclosedRecipients Switch   `env:"SMTP_UNDISCLOSED_RECIPIENTS" envDefault:"off"`
	DSNNotify             []string `env:"SMTP_DSN_NOTIFY" envDefault:"off"`
	DSNReturn             string   `env:"SMTP_DSN_RETURN" envDefault:"off"`

	// Queue.
	QueueMaxAge  time.Duration `env:"QUEUE_MAX_AGE" envDefault:"72h"`
	QueueWorkers int           `env:"QUEUE_WORKERS" envDefault:"2"`
	BounceTo     string        `env:"BOUNCE_TO"`

	// Warnings are problems worth logging that do not prevent startup.
	Warnings []string `env:"-"`
}

// Load reads the configuration from the process environment.
func Load() (*Config, error) { return parse(environ()) }

// LoadPaths reads only what the command line client needs.
func LoadPaths() (Paths, error) {
	return env.ParseAsWithOptions[Paths](env.Options{Environment: environ()})
}

// environ returns the environment without empty variables, so that "SMTP_PORT="
// in a compose file means "use the default".
func environ() map[string]string {
	vars := env.ToMap(os.Environ())
	for k, v := range vars {
		if v == "" {
			delete(vars, k)
		}
	}
	return vars
}

func parse(vars map[string]string) (*Config, error) {
	c, err := env.ParseAsWithOptions[Config](env.Options{Environment: vars})
	if err != nil {
		return nil, err
	}
	for _, name := range []string{"PUID", "PGID"} {
		if vars[name] != "" {
			c.Warnings = append(c.Warnings, name+" is ignored: set the container user instead (docker run --user, or user: in compose)")
		}
	}
	if err := c.finish(); err != nil {
		return nil, err
	}
	return &c, nil
}

// finish resolves derived values and reports every invalid setting at once.
func (c *Config) finish() error {
	var errs []error
	fail := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }

	secret := func(name string, value *string, file string) {
		if file == "" {
			return
		}
		if *value != "" {
			fail("%s and %s_FILE are both set: keep only one", name, name)
		}
		*value = strings.TrimRight(file, "\r\n")
	}
	secret("SMTP_USER", &c.User, c.UserFile)
	secret("SMTP_PASSWORD", &c.Password, c.PasswordFile)

	if c.Host == "" {
		fail("SMTP_HOST is required")
	}
	if c.ListenPort == 0 {
		fail("LISTEN_PORT must not be 0")
	}
	if c.Port == 0 {
		c.Port = 587
		if c.TLS && !c.StartTLS {
			c.Port = 465
		}
	}

	c.Auth = strings.ToLower(c.Auth)
	switch c.Auth {
	case "off":
		if c.User != "" || c.Password != "" {
			c.Warnings = append(c.Warnings, "SMTP_USER and SMTP_PASSWORD are ignored because SMTP_AUTH is off")
		}
	case "on", "plain", "login":
		if c.User == "" || c.Password == "" {
			fail("SMTP_AUTH=%s requires SMTP_USER and SMTP_PASSWORD (or their _FILE variants)", c.Auth)
		}
		if !c.TLS {
			fail("SMTP_AUTH=%s requires SMTP_TLS=on: the password is never sent in clear text", c.Auth)
		}
	default:
		fail("SMTP_AUTH=%s is not supported: use on, off, plain or login", c.Auth)
	}
	if c.TLS && !c.CheckCert {
		c.Warnings = append(c.Warnings, "SMTP_TLS_CHECKCERT is off: the upstream server is not authenticated")
	}

	address := func(name, value string) {
		if value == "" {
			return
		}
		if a, err := mail.ParseAddress(value); err != nil || a.Address != value {
			fail("%s=%s is not a plain email address", name, value)
		}
	}
	// "%U@%H" is a valid address, but never what the user means.
	if strings.Contains(c.From, "%") {
		fail("SMTP_FROM=%s: msmtp substitution patterns are not supported", c.From)
	}
	address("SMTP_FROM", c.From)
	address("BOUNCE_TO", c.BounceTo)
	if !c.AllowFromOverride && c.From == "" {
		fail("SMTP_ALLOW_FROM_OVERRIDE=off requires SMTP_FROM")
	}
	if strings.ContainsAny(c.Domain, " \t\r\n") {
		fail("SMTP_DOMAIN must not contain spaces")
	}

	oneOf := func(name string, value *string, allowed ...string) {
		*value = strings.ToLower(*value)
		if !slices.Contains(allowed, *value) {
			fail("%s=%s is not valid: use %s", name, *value, strings.Join(allowed, ", "))
		}
	}
	oneOf("SMTP_SET_FROM_HEADER", &c.SetFromHeader, "auto", "on", "off")
	oneOf("SMTP_SET_DATE_HEADER", &c.SetDateHeader, "auto", "off")
	oneOf("SMTP_DSN_RETURN", &c.DSNReturn, "off", "headers", "full")
	for i := range c.DSNNotify {
		c.DSNNotify[i] = strings.TrimSpace(c.DSNNotify[i])
		oneOf("SMTP_DSN_NOTIFY", &c.DSNNotify[i], "off", "never", "failure", "delay", "success")
		if len(c.DSNNotify) > 1 && (c.DSNNotify[i] == "off" || c.DSNNotify[i] == "never") {
			fail("SMTP_DSN_NOTIFY: %s cannot be combined with other values", c.DSNNotify[i])
		}
	}

	if c.MaxMessageSize <= 0 {
		fail("MAX_MESSAGE_SIZE must be positive")
	}
	if c.QueueMaxAge <= 0 {
		fail("QUEUE_MAX_AGE must be positive")
	}
	if c.QueueWorkers < 1 {
		fail("QUEUE_WORKERS must be at least 1")
	}
	return errors.Join(errs...)
}

// Upstream is the host:port of the server mail is relayed to.
func (c *Config) Upstream() string {
	return net.JoinHostPort(c.Host, strconv.Itoa(int(c.Port)))
}

// Notify is the value of the DSN NOTIFY parameter, nil when it is not sent.
func (c *Config) Notify() []smtp.DSNNotify {
	var out []smtp.DSNNotify
	for _, v := range c.DSNNotify {
		if v != "off" {
			out = append(out, smtp.DSNNotify(strings.ToUpper(v)))
		}
	}
	return out
}

// Return is the value of the DSN RET parameter, empty when it is not sent.
func (c *Config) Return() smtp.DSNReturn {
	switch c.DSNReturn {
	case "headers":
		return smtp.DSNReturnHeaders
	case "full":
		return smtp.DSNReturnFull
	}
	return ""
}

// Allowed reports whether a client may use the relay.
func (c *Config) Allowed(ip netip.Addr) bool {
	ip = ip.Unmap().WithZone("")
	return slices.ContainsFunc(c.AllowedNetworks, func(n Network) bool { return n.Contains(ip) })
}

// Switch is an on/off setting.
type Switch bool

func (s *Switch) UnmarshalText(text []byte) error {
	switch strings.ToLower(string(text)) {
	case "on", "yes":
		*s = true
	case "off", "no":
		*s = false
	default:
		b, err := strconv.ParseBool(string(text))
		if err != nil {
			return fmt.Errorf("%q is not valid: use on or off", text)
		}
		*s = Switch(b)
	}
	return nil
}

// ByteSize is a size such as 25M.
type ByteSize int64

func (b *ByteSize) UnmarshalText(text []byte) error {
	n, err := units.RAMInBytes(string(text))
	*b = ByteSize(n)
	return err
}

// Network is a CIDR block or a single address.
type Network struct{ netip.Prefix }

func (n *Network) UnmarshalText(text []byte) error {
	s := strings.TrimSpace(string(text))
	if ip, err := netip.ParseAddr(s); err == nil {
		n.Prefix = netip.PrefixFrom(ip, ip.BitLen())
		return nil
	}
	p, err := netip.ParsePrefix(s)
	if err != nil {
		return fmt.Errorf("%q is not a network: use an address or a CIDR block", s)
	}
	n.Prefix = p
	return nil
}
