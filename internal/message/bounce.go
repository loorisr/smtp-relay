package message

import (
	"bytes"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/emersion/go-message"
)

// Failure is a recipient that will not receive the message.
type Failure struct {
	Addr   string
	Status string // RFC 3463 code such as 5.1.1
	Error  string
}

// Bounce describes a non-delivery report (RFC 3464).
type Bounce struct {
	ID       string // of the bounce itself
	From     string
	To       string
	Domain   string
	Upstream string // address of the server, or list of addresses
	Sender   string
	Arrival  time.Time
	Failures []Failure
	Original []byte // the undelivered message, of which only the header is sent
}

func (b Bounce) Bytes(now time.Time) ([]byte, error) {
	var h message.Header
	h.SetContentType("multipart/report", map[string]string{"report-type": "delivery-status"})
	h.Set("Mime-Version", "1.0")
	h.Set("Auto-Submitted", "auto-replied")
	h.Set("Message-Id", "<"+b.ID+"@"+b.Domain+">")
	h.Set("Subject", "Undelivered mail returned to sender")
	h.Set("To", formatAddress("", b.To))
	h.Set("From", formatAddress("Mail Delivery System", b.From))
	h.Set("Date", now.Format(dateLayout))

	var text, status strings.Builder
	fmt.Fprintf(&text, "A message could not be delivered.\r\n\r\nUpstream: %s\r\nSender: <%s>\r\nReceived by the relay: %s\r\n\r\n",
		b.Upstream, b.Sender, b.Arrival.Format(dateLayout))
	fmt.Fprintf(&status, "Reporting-MTA: dns; %s\r\nArrival-Date: %s\r\n", b.Domain, b.Arrival.Format(dateLayout))
	for _, f := range b.Failures {
		reason := strings.Join(strings.Fields(f.Error), " ") // keep it on one line
		fmt.Fprintf(&text, "<%s>:\r\n    %s\r\n\r\n", f.Addr, reason)
		fmt.Fprintf(&status, "\r\nFinal-Recipient: rfc822; %s\r\nAction: failed\r\nStatus: %s\r\nDiagnostic-Code: smtp; %s\r\n",
			f.Addr, f.Status, reason)
	}
	text.WriteString("The headers of the message are attached. The relay keeps the full message for a few days:\r\n" +
		"see the \"smtp-relay queue\" command to retry or delete it.\r\n")
	original, _ := split(b.Original)

	var out bytes.Buffer
	w, err := message.CreateWriter(&out, h)
	if err != nil {
		return nil, err
	}
	for _, part := range []struct{ contentType, body string }{
		{"text/plain", text.String()},
		{"message/delivery-status", status.String()},
		{"text/rfc822-headers", string(original)},
	} {
		var ph message.Header
		params := map[string]string{}
		if part.contentType == "text/plain" {
			params["charset"] = "utf-8"
		}
		ph.SetContentType(part.contentType, params)
		ph.Set("Content-Transfer-Encoding", "8bit")
		pw, err := w.CreatePart(ph)
		if err != nil {
			return nil, err
		}
		if _, err := io.WriteString(pw, part.body); err != nil {
			return nil, err
		}
		if err := pw.Close(); err != nil {
			return nil, err
		}
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}
