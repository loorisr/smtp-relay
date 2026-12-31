package relay

import (
	"net"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loorisr/smtp-relay/internal/config"
	"github.com/loorisr/smtp-relay/internal/smtptest"
)

// backups adds servers after the first one.
func backups(ups ...*smtptest.Server) func(*config.Config) {
	return func(c *config.Config) {
		for _, up := range ups {
			c.Servers = append(c.Servers, server(up))
		}
	}
}

func down(t *testing.T) *smtptest.Server {
	up := new(smtptest.Server)
	up.Down.Store(true)
	return up.Start(t, "127.0.0.1:0")
}

func recipients(up *smtptest.Server) []string {
	var to []string
	for _, m := range up.Messages() {
		to = append(to, m.To...)
	}
	slices.Sort(to)
	return to
}

func TestFailoverWhenServersAreDown(t *testing.T) {
	t.Parallel()
	first := down(t)
	second := down(t)
	third := new(smtptest.Server).Start(t, "127.0.0.1:0")
	r := start(t, first, backups(second, third))
	r.send(t, "app@x.fr", "a@y.fr", "b@y.fr")
	eventually(t, "message is delivered", func() bool { return len(r.list(t)) == 0 })
	if got := recipients(third); !slices.Equal(got, []string{"a@y.fr", "b@y.fr"}) {
		t.Errorf("third server got %v", got)
	}
}

func TestFirstServerIsPreferred(t *testing.T) {
	t.Parallel()
	first := new(smtptest.Server).Start(t, "127.0.0.1:0")
	second := new(smtptest.Server).Start(t, "127.0.0.1:0")
	r := start(t, first, backups(second))
	for range 3 {
		r.send(t, "app@x.fr", "a@y.fr")
	}
	eventually(t, "messages are delivered", func() bool { return len(first.Messages()) == 3 })
	if second.Sessions() != 0 {
		t.Error("the backup server was used")
	}
}

// A server that is down is not tried for each message, but is used again later.
func TestDownServerIsPaused(t *testing.T) {
	t.Parallel()
	first := (&smtptest.Server{StartTLS: true}).Start(t, "127.0.0.1:0")
	second := new(smtptest.Server).Start(t, "127.0.0.1:0")
	r := start(t, first, func(c *config.Config) {
		c.Servers[0].TLS, c.Servers[0].StartTLS, c.Servers[0].Auth = true, true, "on" // AUTH is not offered
		backups(second)(c)
	})
	for i := range 5 {
		r.send(t, "app@x.fr", "a@y.fr")
		eventually(t, "message is delivered", func() bool { return len(second.Messages()) == i+1 })
	}
	r.stop()
	sessions := first.Sessions()
	if sessions == 0 || sessions > 2 { // STARTTLS may count twice
		t.Errorf("first server: %d sessions, want a single attempt", sessions)
	}

	f, now := r.servers, time.Now()
	if order := f.order(now); order[0] != f.servers[1] || order[1] != f.servers[0] {
		t.Error("the first server is not tried last")
	}
	if order := f.order(now.Add(f.pause)); order[0] != f.servers[0] {
		t.Error("the first server is not tried first after the pause")
	}
}

func TestFailoverPerRecipient(t *testing.T) {
	t.Parallel()
	first := &smtptest.Server{OnRcpt: func(to string) error {
		switch to {
		case "busy@y.fr":
			return smtpErr(450, 4, 2, 0, "greylisted")
		case "bad@y.fr":
			return smtpErr(550, 5, 1, 1, "no such user")
		}
		return nil
	}}
	second := new(smtptest.Server).Start(t, "127.0.0.1:0")
	r := start(t, first.Start(t, "127.0.0.1:0"), backups(second))
	r.send(t, "app@x.fr", "good@y.fr", "busy@y.fr", "bad@y.fr")
	eventually(t, "message fails for one recipient", func() bool {
		l := r.list(t)
		return len(l) == 1 && len(l[0].Recipients) == 1 && l[0].Recipients[0].Failed
	})
	if got := recipients(first); !slices.Equal(got, []string{"good@y.fr"}) {
		t.Errorf("first server got %v", got)
	}
	if got := recipients(second); !slices.Equal(got, []string{"busy@y.fr"}) {
		t.Errorf("second server got %v", got)
	}
	if rcpt := r.list(t)[0].Recipients[0]; rcpt.Addr != "bad@y.fr" || !strings.Contains(rcpt.Error, "no such user") {
		t.Errorf("failed recipient = %+v", rcpt)
	}
}

// A backup server may refuse mail that the first one accepts.
func TestBackupRefusalIsNotFinal(t *testing.T) {
	t.Parallel()
	first := down(t)
	second := &smtptest.Server{OnMail: func(string) error { return smtpErr(550, 5, 7, 1, "unknown sender") }}
	r := start(t, first, backups(second.Start(t, "127.0.0.1:0")))
	r.send(t, "app@x.fr", "a@y.fr")
	eventually(t, "several attempts", func() bool { return r.list(t)[0].Attempts >= 3 })
	rcpt := r.list(t)[0].Recipients[0]
	if rcpt.Failed || !strings.Contains(rcpt.Error, "EHLO: ") || !strings.Contains(rcpt.Error, "unknown sender") {
		t.Errorf("recipient = %+v, want a temporary error that names both causes", rcpt)
	}
	first.Down.Store(false)
	eventually(t, "the first server gets the message", func() bool { return len(first.Messages()) == 1 && len(r.list(t)) == 0 })
}

// The first server decides, even when it is tried last after a pause.
func TestFirstServerRefusalIsFinalAfterPause(t *testing.T) {
	t.Parallel()
	refuse := func(string) error { return smtpErr(550, 5, 1, 1, "no such user") }
	first := (&smtptest.Server{OnRcpt: refuse}).Start(t, "127.0.0.1:0")
	second := (&smtptest.Server{OnRcpt: refuse}).Start(t, "127.0.0.1:0")
	r := start(t, first, backups(second))
	r.servers.servers[0].failedAt.Store(time.Now().UnixNano())
	r.send(t, "app@x.fr", "a@y.fr")
	eventually(t, "message fails", func() bool { l := r.list(t); return len(l) == 1 && !l[0].FailedAt.IsZero() })
	if second.Sessions() != 1 || first.Sessions() != 1 {
		t.Errorf("sessions = %d, %d", first.Sessions(), second.Sessions())
	}
}

func TestFailoverFromSilentServer(t *testing.T) {
	t.Parallel()
	l, err := net.Listen("tcp", "127.0.0.1:0") // accepts connections, never answers
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	second := new(smtptest.Server).Start(t, "127.0.0.1:0")
	silent := &smtptest.Server{Host: "127.0.0.1", Port: uint16(l.Addr().(*net.TCPAddr).Port)}
	r := start(t, silent, backups(second))
	r.servers.servers[0].connectTimeout = 100 * time.Millisecond
	r.send(t, "app@x.fr", "a@y.fr")
	eventually(t, "message is delivered", func() bool { return len(second.Messages()) == 1 })
}

func TestShutdownDoesNotFailOver(t *testing.T) {
	t.Parallel()
	reached, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	var once atomic.Bool
	first := &smtptest.Server{OnData: func() error {
		if once.CompareAndSwap(false, true) {
			close(reached)
		}
		<-release
		return nil
	}}
	second := new(smtptest.Server).Start(t, "127.0.0.1:0")
	r := start(t, first.Start(t, "127.0.0.1:0"), backups(second))
	r.send(t, "app@x.fr", "a@y.fr")
	<-reached
	r.abort()
	if l := r.list(t); second.Sessions() != 0 || len(l) != 1 || l[0].Attempts != 0 {
		t.Errorf("backup sessions = %d, queue = %+v", second.Sessions(), l)
	}
}

// An account that reached its sending limit says nothing about the message.
func TestSendingLimitIsTemporary(t *testing.T) {
	t.Parallel()
	limit := func() error { return smtpErr(550, 5, 4, 5, "Daily user sending limit exceeded.") }

	t.Run("backup server", func(t *testing.T) {
		t.Parallel()
		first := (&smtptest.Server{OnData: limit}).Start(t, "127.0.0.1:0")
		second := new(smtptest.Server).Start(t, "127.0.0.1:0")
		r := start(t, first, backups(second))
		r.send(t, "app@x.fr", "a@y.fr")
		eventually(t, "message is delivered", func() bool { return len(second.Messages()) == 1 && len(r.list(t)) == 0 })
	})
	t.Run("single server", func(t *testing.T) {
		t.Parallel()
		var tries atomic.Int32
		up := (&smtptest.Server{OnData: func() error {
			if tries.Add(1) < 3 {
				return limit()
			}
			return nil
		}}).Start(t, "127.0.0.1:0")
		r := start(t, up, nil)
		r.send(t, "app@x.fr", "a@y.fr")
		eventually(t, "message is delivered", func() bool { return len(up.Messages()) == 1 && len(r.list(t)) == 0 })
	})
}

func TestPermanent(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{smtpErr(550, 5, 4, 5, "Daily SMTP relay limit exceeded for user."), false},
		{smtpErr(550, 5, 7, 1, "Daily SMTP relay sending\nlimit exceeded for this customer."), false},
		{smtpErr(550, 5, 7, 1, "This email has been rate limited."), false},
		{smtpErr(550, 5, 7, 1, "This message is likely unsolicited email."), true},
		{smtpErr(550, 5, 2, 1, "The user you are trying to contact is receiving email at a rate that prevents delivery."), true},
		{smtpErr(552, 5, 2, 2, "The recipient's inbox is out of storage space and inactive."), true},
		{smtpErr(550, 5, 1, 1, "no such user"), true},
		{smtpErr(535, 5, 7, 8, "bad credentials"), false},
		{smtpErr(451, 4, 3, 0, "busy"), false},
	} {
		if got := permanent(tc.err); got != tc.want {
			t.Errorf("permanent(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}
