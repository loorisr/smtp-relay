package main

import (
	"bytes"
	"encoding/pem"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/emersion/go-smtp"

	"github.com/loorisr/smtp-relay/internal/smtptest"
)

// The tests run the real program: the test binary acts as smtp-relay when this
// variable is set.
const actAsRelay = "SMTP_RELAY_TEST_MAIN"

func TestMain(m *testing.M) {
	if os.Getenv(actAsRelay) != "" {
		main()
		return
	}
	os.Exit(m.Run())
}

type program struct {
	t    *testing.T
	port int
	env  []string
}

func newProgram(t *testing.T, env ...string) *program {
	port := freePort(t)
	return &program{t, port, append([]string{actAsRelay + "=1", "DATA_DIR=" + t.TempDir(), fmt.Sprintf("LISTEN_PORT=%d", port)}, env...)}
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func (p *program) command(args ...string) *exec.Cmd {
	cmd := exec.Command(os.Args[0], args...)
	// The race detector makes programs wait for a second when they exit.
	cmd.Env = append([]string{"GORACE=atexit_sleep_ms=0"}, p.env...)
	return cmd
}

func (p *program) run(args ...string) string {
	p.t.Helper()
	out, err := p.command(args...).CombinedOutput()
	if err != nil {
		p.t.Fatalf("smtp-relay %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func (p *program) start() *exec.Cmd {
	p.t.Helper()
	cmd := p.command()
	cmd.Stdout, cmd.Stderr = p.t.Output(), p.t.Output()
	if err := cmd.Start(); err != nil {
		p.t.Fatal(err)
	}
	p.t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	p.eventually("the relay is healthy", func() bool { return p.command("healthcheck").Run() == nil })
	return cmd
}

func (p *program) send(to string) {
	p.t.Helper()
	c, err := smtp.Dial(fmt.Sprintf("127.0.0.1:%d", p.port))
	if err != nil {
		p.t.Fatal(err)
	}
	defer c.Close()
	if err := c.SendMail("app@x.fr", []string{to}, strings.NewReader("Subject: test\r\n\r\nbody\r\n")); err != nil {
		p.t.Fatal(err)
	}
}

func (p *program) eventually(what string, ok func() bool) {
	p.t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			p.t.Fatalf("timeout: %s", what)
		}
	}
}

func TestCrashRecovery(t *testing.T) {
	t.Parallel()
	upstreamPort := freePort(t)
	p := newProgram(t, "SMTP_HOST=127.0.0.1", fmt.Sprintf("SMTP_PORT=%d", upstreamPort), "SMTP_TLS=off")
	cmd := p.start()

	// The upstream server is down.
	p.send("a@y.fr")
	p.send("b@y.fr")
	p.eventually("both deliveries are deferred", func() bool { return strings.Count(p.run("queue", "list"), "connection refused") == 2 })
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	cmd.Wait()
	if out, err := p.command("healthcheck").CombinedOutput(); err == nil || !bytes.Contains(out, []byte("is it running?")) {
		t.Errorf("healthcheck of a dead relay: %v %s", err, out)
	}

	up := new(smtptest.Server).Start(t, fmt.Sprintf("127.0.0.1:%d", upstreamPort))
	cmd = p.start()
	list := strings.Split(strings.TrimSpace(p.run("queue", "list")), "\n")
	if len(list) != 3 || !strings.Contains(list[1], "a@y.fr") || !strings.Contains(list[2], "b@y.fr") {
		t.Fatalf("queue after the crash:\n%s", strings.Join(list, "\n"))
	}
	p.run("queue", "delete", strings.Fields(list[1])[0])
	p.run("queue", "retry", "all")
	p.eventually("the queue is empty", func() bool { return strings.Contains(p.run("queue", "list"), "queue is empty") })
	if m := up.Messages(); len(m) != 1 || m[0].To[0] != "b@y.fr" {
		t.Errorf("delivered = %+v", m)
	}

	cmd.Process.Signal(syscall.SIGTERM)
	if err := cmd.Wait(); err != nil {
		t.Errorf("stop: %v", err)
	}
}

func TestTLSWithSecretFile(t *testing.T) {
	t.Parallel()
	up := (&smtptest.Server{StartTLS: true, Mechanisms: []string{"PLAIN"}}).Start(t, "127.0.0.1:0")
	dir := t.TempDir()
	password, ca := filepath.Join(dir, "password"), filepath.Join(dir, "ca.pem")
	os.WriteFile(password, []byte("secret\n"), 0o600)
	os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: up.Cert.Raw}), 0o600)

	p := newProgram(t, "SMTP_HOST=127.0.0.1", fmt.Sprintf("SMTP_PORT=%d", up.Port), "SMTP_AUTH=on",
		"SMTP_USER=user", "SMTP_PASSWORD_FILE="+password, "SSL_CERT_FILE="+ca)
	p.start()
	p.send("a@y.fr")
	p.eventually("the message is delivered", func() bool { return len(up.Messages()) == 1 })
	if m := up.Messages()[0]; !m.TLS || m.User != "user" {
		t.Errorf("TLS = %v, user = %q", m.TLS, m.User)
	}
}

func TestBackupServer(t *testing.T) {
	t.Parallel()
	var first smtptest.Server
	first.Down.Store(true)
	first.Start(t, "127.0.0.1:0")
	backup := new(smtptest.Server).Start(t, "127.0.0.1:0")
	p := newProgram(t, "SMTP_HOST=127.0.0.1", fmt.Sprintf("SMTP_PORT=%d", first.Port), "SMTP_TLS=off",
		"SMTP_2_HOST=127.0.0.1", fmt.Sprintf("SMTP_2_PORT=%d", backup.Port), "SMTP_2_TLS=off")
	p.start()
	p.send("a@y.fr")
	p.eventually("the backup server gets the message", func() bool { return len(backup.Messages()) == 1 })
	p.eventually("the queue is empty", func() bool { return strings.Contains(p.run("queue", "list"), "queue is empty") })
}

func TestStartupErrors(t *testing.T) {
	t.Parallel()
	p := newProgram(t)
	for want, args := range map[string][]string{
		"SMTP_HOST is required": nil,
		"unknown command":       {"foo"},
		"invalid queue command": {"queue", "retry"},
	} {
		if out, err := p.command(args...).CombinedOutput(); err == nil || !strings.Contains(string(out), want) {
			t.Errorf("%v: %v %s", args, err, out)
		}
	}
}
