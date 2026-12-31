// Command smtp-relay accepts mail from local applications, stores it in a
// persistent queue and relays it to an upstream SMTP server, or to a backup one.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
	_ "time/tzdata" // the scratch image has no time zone files

	"golang.org/x/sync/errgroup"

	"github.com/loorisr/smtp-relay/internal/admin"
	"github.com/loorisr/smtp-relay/internal/config"
	"github.com/loorisr/smtp-relay/internal/queue"
	"github.com/loorisr/smtp-relay/internal/relay"
)

// version is set at build time.
var version = "dev"

// shutdownGrace leaves time to finish current work. Docker kills the container
// 10 seconds after asking it to stop.
const shutdownGrace = 8 * time.Second

const usage = `Usage: smtp-relay [command]

Without a command, run the relay. It is configured with environment variables.

Commands, to use while the relay is running:
  queue list            show queued and failed messages
  queue retry ID...     send messages now, or "all" for the whole queue
  queue delete ID...    drop messages
  healthcheck           exit with status 0 if the relay works
  version               print the version
`

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "smtp-relay:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return serve()
	}
	switch args[0] {
	case "queue":
		return queueCommand(args[1:], os.Stdout)
	case "healthcheck":
		client, err := newClient()
		if err != nil {
			return err
		}
		return client.Health()
	case "version":
		fmt.Println(version)
		return nil
	case "help", "-h", "--help":
		fmt.Print(usage)
		return nil
	}
	return fmt.Errorf("unknown command %q\n\n%s", args[0], usage)
}

func serve() error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("invalid configuration:\n%w", err)
	}
	log := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: cfg.LogLevel}))
	for _, w := range cfg.Warnings {
		log.Warn(w)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	q, err := queue.Open(cfg.Database(), cfg.QueueMaxAge)
	if errors.Is(err, os.ErrPermission) {
		return fmt.Errorf("%w (%s must be writable by uid %d)", err, cfg.DataDir, os.Getuid())
	}
	if err != nil {
		return err
	}
	defer q.Close()

	adminListener, err := admin.Listen(cfg.Socket())
	if err != nil {
		return fmt.Errorf("admin socket: %w", err)
	}
	listener, err := net.Listen("tcp", fmt.Sprintf(":%d", cfg.ListenPort))
	if err != nil {
		return err
	}

	g, ctx := errgroup.WithContext(ctx)
	// hard ends shutdownGrace after ctx and aborts whatever is still running.
	hard, abort := context.WithCancel(context.Background())
	defer abort()
	context.AfterFunc(ctx, func() { time.AfterFunc(shutdownGrace, abort) })

	server := relay.NewServer(cfg, q, log)
	g.Go(func() error {
		if err := server.Serve(relay.Restrict(listener, cfg, log)); ctx.Err() == nil {
			return fmt.Errorf("smtp server: %w", err)
		}
		return nil
	})
	adminServer := &http.Server{Handler: admin.Handler(q)}
	g.Go(func() error {
		if err := adminServer.Serve(adminListener); !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("admin server: %w", err)
		}
		return nil
	})
	worker := relay.NewWorker(cfg, q, log)
	for range cfg.QueueWorkers {
		g.Go(func() error { worker.Run(ctx, hard); return nil })
	}
	g.Go(func() error { worker.Purge(ctx); return nil })
	g.Go(func() error {
		<-ctx.Done()
		log.Info("stopping")
		// Clients that stay connected without sending anything would hold the
		// shutdown back, so they get less time. Exiting disconnects them.
		wait, cancel := context.WithTimeout(hard, shutdownGrace/2)
		defer cancel()
		server.Shutdown(wait)
		return adminServer.Close()
	})

	for _, s := range cfg.Servers {
		log.Info("upstream server", "address", s.Address(), "tls", bool(s.TLS), "auth", s.Auth)
	}
	log.Info("relay started", "version", version, "listen", listener.Addr().String())
	return g.Wait()
}
