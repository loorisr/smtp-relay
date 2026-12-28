package main

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/docker/go-units"

	"github.com/loorisr/smtp-relay/internal/admin"
	"github.com/loorisr/smtp-relay/internal/config"
	"github.com/loorisr/smtp-relay/internal/queue"
)

func newClient() (*admin.Client, error) {
	paths, err := config.LoadPaths()
	if err != nil {
		return nil, err
	}
	return admin.NewClient(paths.Socket()), nil
}

func queueCommand(args []string, out io.Writer) error {
	client, err := newClient()
	if err != nil {
		return err
	}
	switch {
	case len(args) == 1 && args[0] == "list":
		list, err := client.List()
		if err != nil {
			return err
		}
		return printQueue(out, list, time.Now())
	case len(args) == 2 && args[0] == "retry" && args[1] == "all":
		list, err := client.List()
		if err != nil {
			return err
		}
		ids := make([]string, len(list))
		for i, e := range list {
			ids[i] = e.ID
		}
		return forEach(out, ids, "will be sent now", client.Retry)
	case len(args) >= 2 && args[0] == "retry":
		return forEach(out, args[1:], "will be sent now", client.Retry)
	case len(args) >= 2 && args[0] == "delete":
		return forEach(out, args[1:], "deleted", client.Delete)
	}
	return errors.New("invalid queue command\n\n" + usage)
}

func forEach(out io.Writer, ids []string, done string, fn func(string) error) error {
	var errs []error
	for _, id := range ids {
		if err := fn(id); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", id, err))
			continue
		}
		fmt.Fprintln(out, id, done)
	}
	return errors.Join(errs...)
}

func printQueue(out io.Writer, list []queue.Envelope, now time.Time) error {
	if len(list) == 0 {
		_, err := fmt.Fprintln(out, "The queue is empty.")
		return err
	}
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tAGE\tSIZE\tTRIES\tNEXT\tFROM\tTO\tERROR")
	for _, e := range list {
		for _, r := range e.Recipients {
			next := "now"
			if r.Failed {
				next = "failed"
			} else if wait := e.NextAttempt.Sub(now); wait > 0 {
				next = units.HumanDuration(wait)
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%s\t%s\t%s\t%s\n", e.ID, units.HumanDuration(now.Sub(e.Created)),
				units.BytesSize(float64(e.Size)), e.Attempts, next, e.From, r.Addr, strings.Join(strings.Fields(r.Error), " "))
		}
	}
	return w.Flush()
}
