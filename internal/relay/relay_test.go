package relay

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/emersion/go-smtp"

	"github.com/loorisr/smtp-relay/internal/config"
	"github.com/loorisr/smtp-relay/internal/queue"
	"github.com/loorisr/smtp-relay/internal/smtptest"
)

type relay struct {
	cfg     *config.Config
	queue   *queue.Queue
	servers *Failover
	addr    string
	stop    func() // stops the workers and waits for them
	abort   func() // also interrupts current deliveries
}

func server(up *smtptest.Server) config.Server {
	return config.Server{Host: up.Host, Port: up.Port, Auth: "off", CheckCert: true}
}

// start runs a relay in front of up. Retries are almost immediate.
func start(t *testing.T, up *smtptest.Server, edit func(*config.Config)) *relay {
	t.Helper()
	cfg := &config.Config{
		Servers: []config.Server{server(up)}, Domain: "relay.lan",
		AllowFromOverride: true, SetFromHeader: "auto", SetDateHeader: "auto", RemoveBccHeaders: true,
		MaxMessageSize: 1 << 20, QueueMaxAge: time.Hour,
		AllowedNetworks: []config.Network{{Prefix: netip.MustParsePrefix("127.0.0.0/8")}},
	}
	if edit != nil {
		edit(cfg)
	}
	log := slog.New(slog.NewTextHandler(t.Output(), nil))
	q, err := queue.Open(filepath.Join(t.TempDir(), "queue.db"), cfg.QueueMaxAge)
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := NewServer(cfg, q, log)
	go srv.Serve(Restrict(l, cfg, log))

	w := NewWorker(cfg, q, log)
	w.backoff = func(int) time.Duration { return 20 * time.Millisecond }
	if up.Cert != nil {
		w.servers.servers[0].tls.RootCAs = x509Pool(up)
	}
	ctx, cancel := context.WithCancel(context.Background())
	hard, abort := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { w.Run(ctx, hard); close(done) }()
	r := &relay{cfg: cfg, queue: q, servers: w.servers, addr: l.Addr().String()}
	r.stop = func() { cancel(); <-done }
	r.abort = func() { cancel(); abort(); <-done }
	t.Cleanup(func() { srv.Close(); r.abort(); q.Close() })
	return r
}

func (r *relay) send(t *testing.T, from string, to ...string) {
	t.Helper()
	if err := r.trySend(from, "Subject: test\r\nBcc: hidden@x.fr\r\n\r\nbody\r\n.dot\r\n", to...); err != nil {
		t.Fatal(err)
	}
}

func (r *relay) trySend(from, data string, to ...string) error {
	c, err := smtp.Dial(r.addr)
	if err != nil {
		return err
	}
	defer c.Close()
	return c.SendMail(from, to, strings.NewReader(data))
}

func (r *relay) list(t *testing.T) []queue.Envelope {
	t.Helper()
	list, err := r.queue.List()
	if err != nil {
		t.Fatal(err)
	}
	return list
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timeout: %s", what)
		}
	}
}

func smtpErr(code, a, b, c int, msg string) error {
	return &smtp.SMTPError{Code: code, EnhancedCode: smtp.EnhancedCode{a, b, c}, Message: msg}
}

func TestDelivery(t *testing.T) {
	t.Parallel()
	up := new(smtptest.Server).Start(t, "127.0.0.1:0")
	r := start(t, up, func(c *config.Config) {
		c.DSNNotify, c.DSNReturn = []string{"failure"}, "headers"
	})
	r.send(t, "app@x.fr", "a@y.fr", "b@y.fr", "a@y.fr")
	eventually(t, "message is delivered", func() bool { return len(up.Messages()) == 1 && len(r.list(t)) == 0 })

	m := up.Messages()[0]
	if m.From != "app@x.fr" || !slices.Equal(m.To, []string{"a@y.fr", "b@y.fr"}) {
		t.Errorf("envelope = %s %v", m.From, m.To)
	}
	if !strings.HasPrefix(m.Data, "Received: by relay.lan ") || !strings.HasSuffix(m.Data, "From: <app@x.fr>\r\nSubject: test\r\n\r\nbody\r\n.dot\r\n") {
		t.Errorf("data = %q", m.Data)
	}
	if m.Mail.Return != smtp.DSNReturnHeaders || !slices.Equal(m.Rcpt[0].Notify, []smtp.DSNNotify{smtp.DSNNotifyFailure}) {
		t.Errorf("DSN = %v %v", m.Mail.Return, m.Rcpt[0].Notify)
	}
}

func TestSender(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		override   bool
		from, want string
	}{
		"client address wins":     {true, "app@x.fr", "app@x.fr"},
		"client address missing":  {true, "", "relay@x.fr"},
		"client address replaced": {false, "app@x.fr", "relay@x.fr"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			up := new(smtptest.Server).Start(t, "127.0.0.1:0")
			r := start(t, up, func(c *config.Config) {
				c.From, c.AllowFromOverride = "relay@x.fr", config.Switch(tc.override)
			})
			r.send(t, tc.from, "a@y.fr")
			eventually(t, "message is delivered", func() bool { return len(up.Messages()) == 1 })
			if got := up.Messages()[0].From; got != tc.want {
				t.Errorf("from = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestTLSAndAuth(t *testing.T) {
	t.Parallel()
	for name, up := range map[string]*smtptest.Server{
		"STARTTLS PLAIN": {StartTLS: true, Mechanisms: []string{"PLAIN", "LOGIN"}},
		"TLS LOGIN":      {ImplicitTLS: true, Mechanisms: []string{"LOGIN"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			up.Start(t, "127.0.0.1:0")
			r := start(t, up, func(c *config.Config) {
				s := &c.Servers[0]
				s.TLS, s.StartTLS, s.Auth, s.User, s.Password = true, config.Switch(up.StartTLS), "on", "user", "secret"
			})
			r.send(t, "app@x.fr", "a@y.fr")
			eventually(t, "message is delivered", func() bool { return len(up.Messages()) == 1 })
			if m := up.Messages()[0]; !m.TLS && up.StartTLS || m.User != "user" {
				t.Errorf("TLS = %v, user = %q", m.TLS, m.User)
			}
		})
	}
}

// Problems with the server or the configuration must never lose mail.
func TestConnectionProblemsAreTemporary(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		up   *smtptest.Server
		edit func(*config.Config)
		want string
	}{
		"wrong password": {
			&smtptest.Server{StartTLS: true, Mechanisms: []string{"PLAIN"}},
			func(c *config.Config) {
				s := &c.Servers[0]
				s.TLS, s.StartTLS, s.Auth, s.User, s.Password = true, true, "on", "user", "wrong"
			},
			"535",
		},
		"authentication required": {
			&smtptest.Server{Mechanisms: []string{"PLAIN"}}, nil, "530",
		},
		"no STARTTLS": {
			&smtptest.Server{Mechanisms: []string{"PLAIN"}},
			func(c *config.Config) {
				s := &c.Servers[0]
				s.TLS, s.StartTLS, s.Auth, s.User, s.Password = true, true, "on", "user", "secret"
			},
			"STARTTLS",
		},
		"wrong certificate name": {
			&smtptest.Server{StartTLS: true},
			func(c *config.Config) { s := &c.Servers[0]; s.TLS, s.StartTLS, s.Host = true, true, "localhost" },
			"certificate",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := start(t, tc.up.Start(t, "127.0.0.1:0"), tc.edit)
			r.send(t, "app@x.fr", "a@y.fr")
			eventually(t, "several attempts", func() bool { l := r.list(t); return len(l) == 1 && l[0].Attempts >= 3 })
			rcpt := r.list(t)[0].Recipients[0]
			if rcpt.Failed || !strings.Contains(rcpt.Error, tc.want) {
				t.Errorf("recipient = %+v, want a temporary error with %q", rcpt, tc.want)
			}
			if len(tc.up.Messages()) != 0 {
				t.Error("message was delivered")
			}
		})
	}
}

func TestCertificateCheckCanBeDisabled(t *testing.T) {
	t.Parallel()
	up := (&smtptest.Server{StartTLS: true}).Start(t, "127.0.0.1:0")
	r := start(t, up, func(c *config.Config) {
		s := &c.Servers[0]
		s.TLS, s.StartTLS, s.CheckCert, s.Host = true, true, false, "localhost"
	})
	r.send(t, "app@x.fr", "a@y.fr")
	eventually(t, "message is delivered", func() bool { return len(up.Messages()) == 1 })
}

func TestRetryAfterTemporaryErrors(t *testing.T) {
	t.Parallel()
	var tries atomic.Int32
	up := &smtptest.Server{OnData: func() error {
		if tries.Add(1) < 3 {
			return smtpErr(451, 4, 3, 0, "busy")
		}
		return nil
	}}
	r := start(t, up.Start(t, "127.0.0.1:0"), nil)
	r.send(t, "app@x.fr", "a@y.fr")
	eventually(t, "message is delivered", func() bool { return len(up.Messages()) == 1 && len(r.list(t)) == 0 })
}

func TestRecipientsAreIndependent(t *testing.T) {
	t.Parallel()
	var later atomic.Int32
	up := &smtptest.Server{OnRcpt: func(to string) error {
		if to == "bad@y.fr" {
			return smtpErr(550, 5, 1, 1, "no such user")
		}
		if to == "later@y.fr" && later.Add(1) < 3 {
			return smtpErr(450, 4, 2, 0, "greylisted")
		}
		return nil
	}}
	r := start(t, up.Start(t, "127.0.0.1:0"), func(c *config.Config) { c.BounceTo = "admin@x.fr" })
	r.send(t, "app@x.fr", "good@y.fr", "bad@y.fr", "later@y.fr")
	eventually(t, "3 messages are delivered", func() bool { return len(up.Messages()) == 3 })

	var to []string
	for _, m := range up.Messages() {
		to = append(to, strings.Join(m.To, ","))
		if m.To[0] == "admin@x.fr" && (m.From != "" || !strings.Contains(m.Data, "Status: 5.1.1") || !strings.Contains(m.Data, "bad@y.fr")) {
			t.Errorf("bounce from %q = %s", m.From, m.Data)
		}
	}
	slices.Sort(to)
	if !slices.Equal(to, []string{"admin@x.fr", "good@y.fr", "later@y.fr"}) {
		t.Errorf("deliveries = %v", to)
	}
	eventually(t, "only the failed recipient is left", func() bool {
		l := r.list(t)
		return len(l) == 1 && len(l[0].Recipients) == 1 && l[0].Recipients[0].Addr == "bad@y.fr" &&
			l[0].Recipients[0].Failed && !l[0].FailedAt.IsZero()
	})
}

func TestBouncesDoNotBounce(t *testing.T) {
	t.Parallel()
	up := &smtptest.Server{OnMail: func(string) error { return smtpErr(550, 5, 7, 1, "refused") }}
	r := start(t, up.Start(t, "127.0.0.1:0"), func(c *config.Config) { c.BounceTo = "admin@x.fr" })
	r.send(t, "app@x.fr", "a@y.fr")
	failed := func() (n int) {
		for _, e := range r.list(t) {
			if !e.FailedAt.IsZero() {
				n++
			}
		}
		return n
	}
	eventually(t, "message and bounce fail", func() bool { return failed() == 2 })
	time.Sleep(100 * time.Millisecond)
	if n := len(r.list(t)); n != 2 {
		t.Errorf("%d messages in the queue, want 2", n)
	}
}

func TestExpiry(t *testing.T) {
	t.Parallel()
	up := &smtptest.Server{OnData: func() error { return smtpErr(451, 4, 3, 0, "busy") }}
	r := start(t, up.Start(t, "127.0.0.1:0"), func(c *config.Config) { c.QueueMaxAge = 100 * time.Millisecond })
	r.send(t, "app@x.fr", "a@y.fr")
	eventually(t, "message expires", func() bool { l := r.list(t); return len(l) == 1 && !l[0].FailedAt.IsZero() })
	if e := r.list(t)[0].Recipients[0].Error; !strings.Contains(e, "gave up after 100ms") || !strings.Contains(e, "busy") {
		t.Errorf("error = %q", e)
	}
}

func TestShutdown(t *testing.T) {
	t.Parallel()
	reached, release := make(chan struct{}, 1), make(chan struct{})
	hang := func() error { reached <- struct{}{}; <-release; return nil }

	t.Run("waits for the current delivery", func(t *testing.T) {
		up := (&smtptest.Server{OnData: hang}).Start(t, "127.0.0.1:0")
		r := start(t, up, nil)
		r.send(t, "app@x.fr", "a@y.fr")
		<-reached
		time.AfterFunc(50*time.Millisecond, func() { release <- struct{}{} })
		r.stop()
		if len(up.Messages()) != 1 || len(r.list(t)) != 0 {
			t.Errorf("%d delivered, %d queued", len(up.Messages()), len(r.list(t)))
		}
	})
	t.Run("does not count an interrupted attempt", func(t *testing.T) {
		up := (&smtptest.Server{OnData: hang}).Start(t, "127.0.0.1:0")
		r := start(t, up, nil)
		r.send(t, "app@x.fr", "a@y.fr")
		<-reached
		r.abort()
		close(release)
		if l := r.list(t); len(l) != 1 || l[0].Attempts != 0 || len(l[0].Pending()) != 1 || l[0].NextAttempt.After(time.Now()) {
			t.Errorf("queue = %+v", l)
		}
	})
}

func TestIncomingLimits(t *testing.T) {
	t.Parallel()
	up := new(smtptest.Server).Start(t, "127.0.0.1:0")
	r := start(t, up, nil)
	r.stop()

	if err := r.trySend("app@x.fr", strings.Repeat("0123456789abcde\n", 1<<16)+"x", "a@y.fr"); err == nil || !strings.Contains(err.Error(), "552") {
		t.Errorf("too large: err = %v", err)
	}
	if err := r.trySend("app@x.fr", strings.Repeat("Received: x\r\n", 60)+"\r\n", "a@y.fr"); err == nil || !strings.Contains(err.Error(), "554") {
		t.Errorf("loop: err = %v", err)
	}
	if n := len(r.list(t)); n != 0 {
		t.Errorf("%d messages were queued", n)
	}
	if err := r.trySend("app@x.fr", "Subject: long line\r\n\r\n"+strings.Repeat("x", 100_000), "a@y.fr"); err != nil {
		t.Errorf("long line: %v", err)
	}
	r.queue.Close() // stands for a full disk
	if err := r.trySend("app@x.fr", "\r\n", "a@y.fr"); err == nil || !strings.Contains(err.Error(), "452") {
		t.Errorf("storage error: err = %v", err)
	}
}

func TestAllowedNetworks(t *testing.T) {
	t.Parallel()
	up := new(smtptest.Server).Start(t, "127.0.0.1:0")
	r := start(t, up, func(c *config.Config) {
		c.AllowedNetworks = []config.Network{{Prefix: netip.MustParsePrefix("192.0.2.0/24")}}
	})
	conn, err := net.Dial("tcp", r.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	if got, err := io.ReadAll(conn); string(got) != "554 5.7.1 Access denied\r\n" || err != nil {
		t.Errorf("got %q, %v", got, err)
	}
}

func TestBackoff(t *testing.T) {
	t.Parallel()
	for attempts, want := range map[int]time.Duration{1: time.Minute, 2: 2 * time.Minute, 6: 32 * time.Minute, 7: time.Hour, 1000: time.Hour} {
		if got := backoff(attempts); got != want {
			t.Errorf("backoff(%d) = %s, want %s", attempts, got, want)
		}
	}
}
