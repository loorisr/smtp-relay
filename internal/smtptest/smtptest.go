// Package smtptest provides a fake upstream SMTP server for tests.
package smtptest

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"log"
	"net"
	"net/http/httptest"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/emersion/go-sasl"
	"github.com/emersion/go-smtp"
)

type Message struct {
	From string
	To   []string
	Data string
	TLS  bool
	User string
	Mail smtp.MailOptions
	Rcpt []smtp.RcptOptions
}

type Server struct {
	// Hooks decide the response to each command. Nil accepts everything.
	OnMail func(from string) error
	OnRcpt func(to string) error
	OnData func() error

	// Down simulates an outage: connections are closed at once. The port stays
	// reserved, so that no other server can get it in the meantime.
	Down atomic.Bool

	StartTLS    bool
	ImplicitTLS bool
	Mechanisms  []string // enables AUTH, for user "user" and password "secret"

	Host string
	Port uint16
	Cert *x509.Certificate

	mu       sync.Mutex
	messages []Message
	sessions int
}

// Start listens on addr, such as "127.0.0.1:0", until the end of the test.
func (s *Server) Start(t testing.TB, addr string) *Server {
	t.Helper()
	l, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	host, port, _ := net.SplitHostPort(l.Addr().String())
	n, _ := strconv.Atoi(port)
	s.Host, s.Port = host, uint16(n)

	l = &outage{l, &s.Down}

	srv := smtp.NewServer(smtp.BackendFunc(func(c *smtp.Conn) (smtp.Session, error) {
		s.mu.Lock()
		s.sessions++
		s.mu.Unlock()
		return &session{srv: s, conn: c}, nil
	}))
	srv.EnableDSN = true
	srv.AllowInsecureAuth = true
	srv.MaxLineLength = 1 << 20
	srv.ErrorLog = log.New(io.Discard, "", 0)
	if s.StartTLS || s.ImplicitTLS {
		ts := httptest.NewUnstartedServer(nil) // for its certificate, valid for 127.0.0.1
		ts.StartTLS()
		t.Cleanup(ts.Close)
		s.Cert = ts.Certificate()
		cfg := &tls.Config{Certificates: ts.TLS.Certificates}
		if s.ImplicitTLS {
			l = tls.NewListener(l, cfg)
		} else {
			srv.TLSConfig = cfg
		}
	}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	return s
}

type outage struct {
	net.Listener
	down *atomic.Bool
}

func (o *outage) Accept() (net.Conn, error) {
	for {
		conn, err := o.Listener.Accept()
		if err != nil || !o.down.Load() {
			return conn, err
		}
		conn.Close()
	}
}

func (s *Server) Messages() []Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.messages)
}

// Sessions counts the EHLO commands that opened a session.
func (s *Server) Sessions() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessions
}

type session struct {
	srv  *Server
	conn *smtp.Conn
	user string
	msg  Message
}

func (s *session) Reset()        { s.msg = Message{} }
func (s *session) Logout() error { return nil }

func (s *session) AuthMechanisms() []string { return s.srv.Mechanisms }

func (s *session) Auth(mech string) (sasl.Server, error) {
	check := func(user, password string) error {
		if user != "user" || password != "secret" {
			return smtp.ErrAuthFailed
		}
		s.user = user
		return nil
	}
	if mech == sasl.Login {
		return &loginServer{check: check}, nil
	}
	return sasl.NewPlainServer(func(_, user, password string) error { return check(user, password) }), nil
}

func (s *session) Mail(from string, opts *smtp.MailOptions) error {
	if len(s.srv.Mechanisms) > 0 && s.user == "" {
		return &smtp.SMTPError{Code: 530, EnhancedCode: smtp.EnhancedCode{5, 7, 0}, Message: "Authentication required"}
	}
	_, isTLS := s.conn.TLSConnectionState()
	s.msg = Message{From: from, TLS: isTLS, User: s.user, Mail: *opts}
	if s.srv.OnMail != nil {
		return s.srv.OnMail(from)
	}
	return nil
}

func (s *session) Rcpt(to string, opts *smtp.RcptOptions) error {
	if s.srv.OnRcpt != nil {
		if err := s.srv.OnRcpt(to); err != nil {
			return err
		}
	}
	s.msg.To = append(s.msg.To, to)
	s.msg.Rcpt = append(s.msg.Rcpt, *opts)
	return nil
}

func (s *session) Data(r io.Reader) error {
	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	if s.srv.OnData != nil {
		if err := s.srv.OnData(); err != nil {
			return err
		}
	}
	s.msg.Data = string(data)
	s.srv.mu.Lock()
	defer s.srv.mu.Unlock()
	s.srv.messages = append(s.srv.messages, s.msg)
	return nil
}

// loginServer implements the LOGIN mechanism, which go-sasl only has for clients.
type loginServer struct {
	check func(user, password string) error
	step  int
	user  string
}

func (l *loginServer) Next(response []byte) (challenge []byte, done bool, err error) {
	l.step++
	switch l.step {
	case 1:
		if response == nil {
			return []byte("Username:"), false, nil
		}
		l.step++
		fallthrough
	case 2:
		l.user = string(response)
		return []byte("Password:"), false, nil
	case 3:
		return nil, true, l.check(l.user, string(response))
	}
	return nil, false, errors.New("unexpected response")
}
