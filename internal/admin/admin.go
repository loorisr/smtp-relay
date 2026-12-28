// Package admin lets the command line talk to the running relay through a Unix
// socket. The queue file is locked by the relay, so nothing else can open it.
package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/loorisr/smtp-relay/internal/queue"
)

// Listen creates the socket. The caller must own the queue, which guarantees
// that an existing socket is a leftover.
func Listen(path string) (net.Listener, error) {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	l, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	return l, os.Chmod(path, 0o600)
}

// Handler serves the queue commands.
func Handler(q *queue.Queue) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, nil)
	})
	mux.HandleFunc("GET /queue", func(w http.ResponseWriter, _ *http.Request) {
		list, err := q.List()
		if err != nil {
			reply(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(list)
	})
	mux.HandleFunc("POST /queue/{id}/retry", func(w http.ResponseWriter, r *http.Request) {
		reply(w, q.Retry(r.PathValue("id")))
	})
	mux.HandleFunc("DELETE /queue/{id}", func(w http.ResponseWriter, r *http.Request) {
		reply(w, q.Delete(r.PathValue("id")))
	})
	return mux
}

func reply(w http.ResponseWriter, err error) {
	switch {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, queue.ErrNotFound):
		http.Error(w, err.Error(), http.StatusNotFound)
	case errors.Is(err, queue.ErrBusy):
		http.Error(w, err.Error(), http.StatusConflict)
	default:
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

// Client calls a running relay.
type Client struct{ http http.Client }

func NewClient(socket string) *Client {
	return &Client{http.Client{
		Timeout: 30 * time.Second,
		Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return new(net.Dialer).DialContext(ctx, "unix", socket)
		}},
	}}
}

func (c *Client) List() ([]queue.Envelope, error) {
	var list []queue.Envelope
	return list, c.call("GET", "/queue", &list)
}

func (c *Client) Health() error          { return c.call("GET", "/health", nil) }
func (c *Client) Retry(id string) error  { return c.call("POST", "/queue/"+id+"/retry", nil) }
func (c *Client) Delete(id string) error { return c.call("DELETE", "/queue/"+id, nil) }

func (c *Client) call(method, path string, out any) error {
	req, err := http.NewRequest(method, "http://relay"+path, nil)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("cannot reach the relay, is it running? %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(resp.Body)
		return errors.New(strings.TrimSpace(string(msg)))
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}
