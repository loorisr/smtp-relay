// Package relay accepts mail over SMTP, queues it and delivers it upstream.
package relay

import (
	"errors"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"time"

	"github.com/emersion/go-smtp"

	"github.com/loorisr/smtp-relay/internal/config"
	"github.com/loorisr/smtp-relay/internal/message"
	"github.com/loorisr/smtp-relay/internal/queue"
)

// NewServer returns the SMTP server that puts incoming mail in the queue. It
// must be served through Restrict.
func NewServer(cfg *config.Config, q *queue.Queue, log *slog.Logger) *smtp.Server {
	b := &backend{cfg: cfg, queue: q, log: log, headers: message.Options{
		Domain:                cfg.Domain,
		FromFullName:          cfg.FromFullName,
		SetFrom:               cfg.SetFromHeader,
		SetDate:               cfg.SetDateHeader == "auto",
		RemoveBcc:             bool(cfg.RemoveBccHeaders),
		UndisclosedRecipients: bool(cfg.UndisclosedRecipients),
	}}
	s := smtp.NewServer(b)
	s.Domain = cfg.Domain
	s.MaxMessageBytes = int64(cfg.MaxMessageSize)
	s.MaxLineLength = 1 << 20 // applications often send HTML on a single line
	s.ReadTimeout = 5 * time.Minute
	s.WriteTimeout = time.Minute
	s.ErrorLog = slog.NewLogLogger(log.Handler(), slog.LevelWarn)
	return s
}

// Restrict returns a listener that turns away clients outside ALLOWED_NETWORKS.
func Restrict(l net.Listener, cfg *config.Config, log *slog.Logger) net.Listener {
	return &restricted{l, cfg, log}
}

type restricted struct {
	net.Listener
	cfg *config.Config
	log *slog.Logger
}

func (r *restricted) Accept() (net.Conn, error) {
	for {
		conn, err := r.Listener.Accept()
		if err != nil || r.cfg.Allowed(clientIP(conn)) {
			return conn, err
		}
		r.log.Warn("connection refused: client is not in ALLOWED_NETWORKS", "client", clientIP(conn))
		conn.SetWriteDeadline(time.Now().Add(time.Second))
		io.WriteString(conn, "554 5.7.1 Access denied\r\n")
		conn.Close()
	}
}

func clientIP(conn net.Conn) netip.Addr {
	ap, _ := netip.ParseAddrPort(conn.RemoteAddr().String())
	return ap.Addr().Unmap()
}

type backend struct {
	cfg     *config.Config
	queue   *queue.Queue
	log     *slog.Logger
	headers message.Options
}

func (b *backend) NewSession(c *smtp.Conn) (smtp.Session, error) {
	return &session{backend: b, client: clientIP(c.Conn()).String()}, nil
}

type session struct {
	*backend
	client string
	from   string
	to     []string
}

func (s *session) Reset()        { s.from, s.to = "", nil }
func (s *session) Logout() error { return nil }

func (s *session) Mail(from string, _ *smtp.MailOptions) error {
	if from == "" || !s.cfg.AllowFromOverride {
		from = s.cfg.From
	}
	s.from = from
	return nil
}

func (s *session) Rcpt(to string, _ *smtp.RcptOptions) error {
	if !slices.Contains(s.to, to) {
		s.to = append(s.to, to)
	}
	return nil
}

func (s *session) Data(r io.Reader) error {
	log := s.log.With("client", s.client, "from", s.from, "to", s.to)
	raw, err := io.ReadAll(r)
	if err != nil {
		log.Warn("message not received", "error", err)
		return err
	}

	id := queue.NewID()
	body, err := s.headers.Prepare(raw, id, s.from, time.Now())
	if errors.Is(err, message.ErrLoop) {
		log.Error("message rejected", "error", err)
		return &smtp.SMTPError{Code: 554, EnhancedCode: smtp.EnhancedCode{5, 4, 6}, Message: err.Error()}
	}
	if err != nil {
		log.Warn("message rejected", "error", err)
		return &smtp.SMTPError{Code: 554, EnhancedCode: smtp.EnhancedCode{5, 6, 0}, Message: err.Error()}
	}

	m := s.queue.New(id, s.from, s.to, body)
	m.Client = s.client
	if err := s.queue.Put(m); err != nil {
		log.Error("message could not be queued", "error", err)
		return &smtp.SMTPError{Code: 452, EnhancedCode: smtp.EnhancedCode{4, 3, 1}, Message: "Cannot store the message, try again later"}
	}
	log.Info("message queued", "id", id, "size", m.Size)
	return nil
}
