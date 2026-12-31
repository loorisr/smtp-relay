package relay

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/emersion/go-sasl"
	"github.com/emersion/go-smtp"

	"github.com/loorisr/smtp-relay/internal/config"
	"github.com/loorisr/smtp-relay/internal/queue"
)

const (
	dialTimeout     = 30 * time.Second
	connectTimeout  = time.Minute // until the session is ready to send mail
	commandTimeout  = 2 * time.Minute
	deliveryTimeout = 30 * time.Minute // whole transaction
)

// Upstream is a server mail is relayed to.
type Upstream struct {
	cfg    *config.Config
	server *config.Server
	tls    *tls.Config

	connectTimeout time.Duration
	failedAt       atomic.Int64 // Unix time in ns of the last failed connection, 0 if it worked
}

func NewUpstream(cfg *config.Config, server *config.Server) *Upstream {
	return &Upstream{cfg: cfg, server: server, connectTimeout: connectTimeout, tls: &tls.Config{
		ServerName:         server.Host,
		InsecureSkipVerify: !bool(server.CheckCert),
	}}
}

// Send delivers a message to the given recipients. It returns one result per
// recipient, nil meaning accepted, and the final response of the server.
func (u *Upstream) Send(parent context.Context, m *queue.Message, to []string) (map[string]error, string) {
	ctx, cancel := context.WithTimeout(parent, deliveryTimeout)
	defer cancel()

	results := make(map[string]error, len(to))
	failAll := func(to []string, err error) (map[string]error, string) {
		for _, addr := range to {
			results[addr] = err
		}
		return results, ""
	}

	c, err := u.connect(ctx)
	if err != nil {
		if parent.Err() == nil { // not a shutdown
			u.failedAt.Store(time.Now().UnixNano())
		}
		// The cause is the server or the configuration, never the message.
		return failAll(to, temporary{err})
	}
	u.failedAt.Store(0)
	defer c.Close()
	defer context.AfterFunc(ctx, func() { c.Close() })()

	if err := c.Mail(m.From, &smtp.MailOptions{Size: int64(len(m.Body)), Return: u.cfg.Return()}); err != nil {
		return failAll(to, err)
	}
	var accepted []string
	for _, addr := range to {
		if err := c.Rcpt(addr, &smtp.RcptOptions{Notify: u.cfg.Notify()}); err != nil {
			results[addr] = err
			continue
		}
		accepted = append(accepted, addr)
	}
	if len(accepted) == 0 {
		quit(c)
		return results, ""
	}

	w, err := c.Data()
	if err != nil {
		return failAll(accepted, err)
	}
	if _, err := w.Write(m.Body); err != nil {
		return failAll(accepted, err)
	}
	resp, err := w.CloseWithResponse()
	if err != nil {
		return failAll(accepted, err)
	}
	for _, addr := range accepted {
		results[addr] = nil
	}
	quit(c)
	return results, resp.StatusText
}

// quit does not wait long: the outcome is known and has yet to be saved.
func quit(c *smtp.Client) {
	c.CommandTimeout = 5 * time.Second
	c.Quit()
}

// connect opens a session that is ready to send mail.
func (u *Upstream) connect(parent context.Context) (_ *smtp.Client, err error) {
	ctx, cancel := context.WithTimeout(parent, u.connectTimeout)
	defer cancel()
	defer func() {
		if err != nil && parent.Err() == nil && ctx.Err() != nil {
			err = fmt.Errorf("session not ready after %s: %w", u.connectTimeout, err)
		}
	}()

	dialer := net.Dialer{Timeout: dialTimeout}
	conn, err := dialer.DialContext(ctx, "tcp", u.server.Address())
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	defer func() {
		if err != nil {
			conn.Close()
		}
	}()

	var c *smtp.Client
	switch {
	case bool(u.server.TLS && u.server.StartTLS):
		if c, err = smtp.NewClientStartTLS(conn, u.tls); err != nil {
			return nil, fmt.Errorf("STARTTLS: %w", err)
		}
	case bool(u.server.TLS):
		tlsConn := tls.Client(conn, u.tls)
		hctx, cancel := context.WithTimeout(ctx, dialTimeout)
		defer cancel()
		if err = tlsConn.HandshakeContext(hctx); err != nil {
			return nil, fmt.Errorf("TLS: %w", err)
		}
		c = smtp.NewClient(tlsConn)
	default:
		c = smtp.NewClient(conn)
	}
	c.CommandTimeout = commandTimeout

	if err = c.Hello(u.cfg.Domain); err != nil {
		return nil, fmt.Errorf("EHLO: %w", err)
	}
	if u.server.Auth != "off" {
		if err = u.auth(c); err != nil {
			return nil, fmt.Errorf("authentication: %w", err)
		}
	}
	return c, nil
}

func (u *Upstream) auth(c *smtp.Client) error {
	mech := u.server.Auth
	if mech == "on" {
		switch {
		case c.SupportsAuth(sasl.Plain):
			mech = "plain"
		case c.SupportsAuth(sasl.Login):
			mech = "login"
		default:
			_, offered := c.Extension("AUTH")
			return fmt.Errorf("server offers neither PLAIN nor LOGIN (offered: %q)", offered)
		}
	}
	if mech == "login" {
		return c.Auth(sasl.NewLoginClient(u.server.User, u.server.Password))
	}
	return c.Auth(sasl.NewPlainClient("", u.server.User, u.server.Password))
}

// temporary marks an error that must not make the message fail, whatever the
// code of the server.
type temporary struct{ error }

func (t temporary) Unwrap() error { return t.error }

// permanent reports whether the server refused the message for good.
func permanent(err error) bool {
	if _, ok := errors.AsType[temporary](err); ok {
		return false
	}
	se, ok := errors.AsType[*smtp.SMTPError](err)
	if !ok || se.Code/100 != 5 || sendingLimit(se) {
		return false
	}
	// Authentication required, failed or too weak: a configuration problem.
	return !slices.Contains([]int{530, 534, 535, 538}, se.Code)
}

// sendingLimit reports whether the server refused the message only because the
// account has sent too much, which Gmail does with a permanent code:
// https://knowledge.workspace.google.com/admin/support/troubleshooting/gmail-smtp-errors-and-codes
func sendingLimit(err *smtp.SMTPError) bool {
	switch err.EnhancedCode {
	case smtp.EnhancedCode{5, 4, 5}:
		return true
	case smtp.EnhancedCode{5, 7, 1}: // also used for spam: only the text tells
		text := strings.ToLower(strings.Join(strings.Fields(err.Message), " "))
		return strings.Contains(text, "sending limit exceeded") || strings.Contains(text, "email has been rate limited")
	}
	return false
}

// status is the RFC 3463 code reported in bounces.
func status(err error) string {
	se, ok := errors.AsType[*smtp.SMTPError](err)
	if !ok || se.Code/100 != 5 || se.EnhancedCode[0] != 5 {
		return "5.0.0"
	}
	return fmt.Sprintf("%d.%d.%d", se.EnhancedCode[0], se.EnhancedCode[1], se.EnhancedCode[2])
}
