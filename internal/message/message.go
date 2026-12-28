// Package message edits the headers of relayed mail and writes bounces.
package message

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"net/mail"
	"regexp"
	"strings"
	"time"

	"github.com/emersion/go-message/textproto"
)

const (
	dateLayout = "Mon, 02 Jan 2006 15:04:05 -0700"
	maxHops    = 50
)

// ErrLoop is returned for a message that has gone through too many servers,
// typically because the relay is configured to send mail to itself.
var ErrLoop = errors.New("too many hops, mail loop detected")

// Options selects the header changes. The fields mirror the msmtp settings.
type Options struct {
	Domain                string
	FromFullName          string
	SetFrom               string // auto, on or off
	SetDate               bool
	RemoveBcc             bool
	UndisclosedRecipients bool
}

// Prepare applies the header changes to a message received from a client. All
// other headers and the body are kept byte for byte.
func (o Options) Prepare(raw []byte, id, from string, now time.Time) ([]byte, error) {
	head, body := split(raw)
	h, err := textproto.ReadHeader(bufio.NewReader(bytes.NewReader(append(head, "\r\n"...))))
	if err != nil {
		return nil, fmt.Errorf("invalid message header: %w", err)
	}
	received := h.FieldsByKey("Received")
	if received.Len() >= maxHops {
		return nil, ErrLoop
	}

	if o.RemoveBcc {
		h.Del("Bcc")
	}
	if o.UndisclosedRecipients {
		h.Del("To")
		h.Del("Cc")
		h.Del("Bcc")
		h.Add("To", "undisclosed-recipients:;")
	}
	if from != "" && (o.SetFrom == "on" || o.SetFrom == "auto" && !h.Has("From")) {
		h.Del("From")
		h.Add("From", formatAddress(o.FromFullName, from))
	}
	if o.SetDate && !h.Has("Date") {
		h.Add("Date", now.Format(dateLayout))
	}
	// Required from relays by RFC 5321, and needed to detect loops. The client
	// address is left out so as not to reveal the internal network.
	h.Add("Received", fmt.Sprintf("by %s (smtp-relay) with ESMTP id %s; %s", o.Domain, id, now.Format(dateLayout)))

	var out bytes.Buffer
	out.Grow(len(raw) + 512)
	if err := textproto.WriteHeader(&out, h); err != nil {
		return nil, err
	}
	out.Write(body)
	return out.Bytes(), nil
}

var fieldStart = regexp.MustCompile(`^[!-9;-~]+[ \t]*:`)

// split separates the header from the body. Some devices send mail without the
// blank line, or without any header: as in other mail servers, the first line
// that cannot belong to a header starts the body.
func split(raw []byte) (head, body []byte) {
	for pos := 0; pos < len(raw); {
		line := raw[pos:]
		if i := bytes.IndexByte(line, '\n'); i >= 0 {
			line = line[:i+1]
		}
		switch {
		case len(bytes.TrimRight(line, "\r\n")) == 0:
			return bytes.Clone(raw[:pos]), raw[pos+len(line):]
		case pos > 0 && (line[0] == ' ' || line[0] == '\t'):
		case fieldStart.Match(line):
		default:
			return bytes.Clone(raw[:pos]), raw[pos:]
		}
		pos += len(line)
	}
	head = bytes.Clone(raw)
	if len(head) > 0 && head[len(head)-1] != '\n' {
		head = append(head, "\r\n"...)
	}
	return head, nil
}

func formatAddress(name, addr string) string {
	if !strings.Contains(addr, "@") { // e.g. "root": valid locally, not for net/mail
		return "<" + addr + ">"
	}
	return (&mail.Address{Name: name, Address: addr}).String()
}
