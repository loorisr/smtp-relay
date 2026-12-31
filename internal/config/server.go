package config

import (
	"errors"
	"fmt"
	"maps"
	"net"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/caarlos0/env/v11"
)

// Server is an upstream server. The variables of the first one start with SMTP_,
// those of the backup servers with SMTP_2_, SMTP_3_... Nothing is inherited from
// one server to the next, so that a password never reaches the wrong one.
type Server struct {
	Host         string `env:"HOST"`
	Port         uint16 `env:"PORT"`
	TLS          Switch `env:"TLS" envDefault:"on"`
	StartTLS     Switch `env:"STARTTLS" envDefault:"on"`
	CheckCert    Switch `env:"TLS_CHECKCERT" envDefault:"on"`
	Auth         string `env:"AUTH" envDefault:"off"`
	User         string `env:"USER"`
	UserFile     string `env:"USER_FILE,file"`
	Password     string `env:"PASSWORD"`
	PasswordFile string `env:"PASSWORD_FILE,file"`

	prefix string // of its variables
}

// Address is the host:port of the server.
func (s *Server) Address() string {
	return net.JoinHostPort(s.Host, strconv.Itoa(int(s.Port)))
}

// Upstreams lists the addresses of the servers, in order of preference.
func (c *Config) Upstreams() []string {
	out := make([]string, len(c.Servers))
	for i := range c.Servers {
		out[i] = c.Servers[i].Address()
	}
	return out
}

var numbered = regexp.MustCompile(`^SMTP_([0-9]+)_(.+)$`)

// parseServers reads the first server and all the backup servers that have at
// least one variable.
func parseServers(vars map[string]string) (servers []Server, warnings []string, err error) {
	params, err := env.GetFieldParams(&Server{})
	if err != nil {
		return nil, nil, err
	}
	var errs []error
	numbers := []int{1}
	for _, name := range slices.Sorted(maps.Keys(vars)) {
		match := numbered.FindStringSubmatch(name)
		if match == nil {
			continue
		}
		if !slices.ContainsFunc(params, func(p env.FieldParams) bool { return p.Key == match[2] }) {
			warnings = append(warnings, name+" is ignored: it is not a setting of a backup server")
			continue
		}
		n, err := strconv.Atoi(match[1])
		if err != nil || n < 2 || strconv.Itoa(n) != match[1] {
			errs = append(errs, fmt.Errorf("%s is not valid: the first server uses SMTP_%s, the next ones SMTP_2_%[2]s, SMTP_3_%[2]s...", name, match[2]))
			continue
		}
		numbers = append(numbers, n)
	}
	slices.Sort(numbers)

	for _, n := range slices.Compact(numbers) {
		prefix := "SMTP_"
		if n > 1 {
			prefix = fmt.Sprintf("SMTP_%d_", n)
		}
		s, err := env.ParseAsWithOptions[Server](env.Options{Environment: vars, Prefix: prefix})
		if err != nil {
			errs = append(errs, fmt.Errorf("%s*: %w", prefix, err))
			continue
		}
		s.prefix = prefix
		servers = append(servers, s)
	}
	return servers, warnings, errors.Join(errs...)
}

// finish resolves derived values and reports every invalid setting at once.
func (s *Server) finish() (warnings []string, err error) {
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
	secret(s.prefix+"USER", &s.User, s.UserFile)
	secret(s.prefix+"PASSWORD", &s.Password, s.PasswordFile)

	if s.Host == "" {
		fail("%sHOST is required", s.prefix)
	}
	if s.Port == 0 {
		s.Port = 587
		if s.TLS && !s.StartTLS {
			s.Port = 465
		}
	}

	s.Auth = strings.ToLower(s.Auth)
	switch s.Auth {
	case "off":
		if s.User != "" || s.Password != "" {
			warnings = append(warnings, fmt.Sprintf("%[1]sUSER and %[1]sPASSWORD are ignored because %[1]sAUTH is off", s.prefix))
		}
	case "on", "plain", "login":
		if s.User == "" || s.Password == "" {
			fail("%[1]sAUTH=%[2]s requires %[1]sUSER and %[1]sPASSWORD (or their _FILE variants)", s.prefix, s.Auth)
		}
		if !s.TLS {
			fail("%[1]sAUTH=%[2]s requires %[1]sTLS=on: the password is never sent in clear text", s.prefix, s.Auth)
		}
	default:
		fail("%sAUTH=%s is not supported: use on, off, plain or login", s.prefix, s.Auth)
	}
	if s.TLS && !s.CheckCert {
		warnings = append(warnings, fmt.Sprintf("%sTLS_CHECKCERT is off: %s is not authenticated", s.prefix, s.Address()))
	}
	return warnings, errors.Join(errs...)
}
