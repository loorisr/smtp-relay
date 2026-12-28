package relay

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"slices"
	"time"

	"github.com/emersion/go-sasl"
	"github.com/emersion/go-smtp"

	"github.com/loorisr/smtp-relay/internal/config"
	"github.com/loorisr/smtp-relay/internal/queue"
)

const (
	dialTimeout     = 30 * time.Second
	commandTimeout  = 2 * time.Minute
	deliveryTimeout = 30 * time.Minute // whole transaction
)

// Upstream is the server all mail is relayed to.
type Upstream struct {
	cfg *config.Config
	tls *tls.Config
}

func NewUpstream(cfg *config.Config) *Upstream {
	return &Upstream{cfg: cfg, tls: &tls.Config{
		ServerName:         cfg.Host,
		InsecureSkipVerify: !bool(cfg.CheckCert),
	}}
}

// Send delivers a message to its pending recipients. It returns one result per
// recipient, nil meaning accepted, and the final response of the server.
func (u *Upstream) Send(ctx context.Context, m *queue.Message) (map[string]error, string) {
	ctx, cancel := context.WithTimeout(ctx, deliveryTimeout)
	defer cancel()

	pending := m.Pending()
	results := make(map[string]error, len(pending))
	failAll := func(to []string, err error) (map[string]error, string) {
		for _, addr := range to {
			results[addr] = err
		}
		return results, ""
	}

	c, err := u.connect(ctx)
	if err != nil {
		// The cause is the server or the configuration, never the message.
		return failAll(pending, temporary{err})
	}
	defer c.Close()
	defer context.AfterFunc(ctx, func() { c.Close() })()

	if err := c.Mail(m.From, &smtp.MailOptions{Size: int64(len(m.Body)), Return: u.cfg.Return()}); err != nil {
		return failAll(pending, err)
	}
	var accepted []string
	for _, addr := range pending {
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
func (u *Upstream) connect(ctx context.Context) (_ *smtp.Client, err error) {
	dialer := net.Dialer{Timeout: dialTimeout}
	conn, err := dialer.DialContext(ctx, "tcp", u.cfg.Upstream())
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
	case bool(u.cfg.TLS && u.cfg.StartTLS):
		if c, err = smtp.NewClientStartTLS(conn, u.tls); err != nil {
			return nil, fmt.Errorf("STARTTLS: %w", err)
		}
	case bool(u.cfg.TLS):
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
	if u.cfg.Auth != "off" {
		if err = u.auth(c); err != nil {
			return nil, fmt.Errorf("authentication: %w", err)
		}
	}
	return c, nil
}

func (u *Upstream) auth(c *smtp.Client) error {
	mech := u.cfg.Auth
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
		return c.Auth(sasl.NewLoginClient(u.cfg.User, u.cfg.Password))
	}
	return c.Auth(sasl.NewPlainClient("", u.cfg.User, u.cfg.Password))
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
	if !ok || se.Code/100 != 5 {
		return false
	}
	// Authentication required, failed or too weak: a configuration problem.
	return !slices.Contains([]int{530, 534, 535, 538}, se.Code)
}

// status is the RFC 3463 code reported in bounces.
func status(err error) string {
	se, ok := errors.AsType[*smtp.SMTPError](err)
	if !ok || se.Code/100 != 5 || se.EnhancedCode[0] != 5 {
		return "5.0.0"
	}
	return fmt.Sprintf("%d.%d.%d", se.EnhancedCode[0], se.EnhancedCode[1], se.EnhancedCode[2])
}
