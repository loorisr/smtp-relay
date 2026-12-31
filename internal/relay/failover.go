package relay

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/loorisr/smtp-relay/internal/config"
	"github.com/loorisr/smtp-relay/internal/queue"
)

// downPause is how long a server that could not be reached is tried last, so
// that each message does not have to wait for it to time out.
const downPause = 5 * time.Minute

// Failover sends mail through the first server that accepts it.
type Failover struct {
	servers []*Upstream // in order of preference
	pause   time.Duration
}

func NewFailover(cfg *config.Config) *Failover {
	f := &Failover{pause: downPause}
	for i := range cfg.Servers {
		f.servers = append(f.servers, NewUpstream(cfg, &cfg.Servers[i]))
	}
	return f
}

// Send delivers a message to its pending recipients. It returns one result per
// recipient, nil meaning accepted.
//
// Recipients that a server did not accept are offered to the next one. Only the
// first server can refuse them for good: a backup server may do so because of
// its own rules, which must not lose mail while the first one is down.
func (f *Failover) Send(ctx context.Context, m *queue.Message, log *slog.Logger) map[string]error {
	pending := m.Pending()
	results := make(map[string]error, len(pending))
	postponed := make(map[string]error, len(pending))

	order := f.order(time.Now())
	for i, u := range order {
		sent, response := u.Send(ctx, m, pending)
		var accepted, left []string
		var reason error
		for _, addr := range pending {
			err := sent[addr]
			if err == nil {
				results[addr] = nil
				accepted = append(accepted, addr)
				continue
			}
			reason = err
			if len(f.servers) > 1 {
				err = fmt.Errorf("%s: %w", u.server.Address(), err)
			}
			if u == f.servers[0] && permanent(err) {
				results[addr] = err
				continue
			}
			if previous := postponed[addr]; previous != nil {
				err = fmt.Errorf("%w; %w", previous, err)
			}
			postponed[addr] = err
			left = append(left, addr)
		}
		if len(accepted) > 0 {
			log.Info("message sent", "to", accepted, "upstream", u.server.Address(), "response", response,
				"delay", time.Since(m.Created).Round(time.Millisecond))
		}
		pending = left
		if len(pending) == 0 || ctx.Err() != nil {
			break
		}
		if i+1 < len(order) {
			log.Warn("trying another server", "to", pending, "failed", u.server.Address(),
				"next", order[i+1].server.Address(), "error", reason)
		}
	}
	for _, addr := range pending {
		results[addr] = temporary{postponed[addr]}
	}
	return results
}

// order returns all the servers, those that were recently down last.
func (f *Failover) order(now time.Time) []*Upstream {
	var up, down []*Upstream
	for _, u := range f.servers {
		if failed := u.failedAt.Load(); failed != 0 && now.Sub(time.Unix(0, failed)) < f.pause {
			down = append(down, u)
		} else {
			up = append(up, u)
		}
	}
	return append(up, down...)
}
