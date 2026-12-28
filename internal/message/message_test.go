package message

import (
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-message"
)

var now = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

// Long added lines are folded.
const received = "Received: by relay.lan (smtp-relay) with ESMTP id ID1; Fri, 02 Jan 2026\r\n 03:04:05 +0000\r\n"

func TestPrepare(t *testing.T) {
	defaults := Options{Domain: "relay.lan", SetFrom: "auto", SetDate: true, RemoveBcc: true}
	const date = "Date: Fri, 02 Jan 2026 03:04:05 +0000\r\n"
	for name, tc := range map[string]struct {
		edit     func(*Options)
		from     string
		in, want string
	}{
		"complete message is kept byte for byte": {
			in:   "from:  A <a@x.fr>\r\nDATE: x\r\nX-Folded: a\r\n\tb\r\nSubject: caf\xc3\xa9\r\n\r\nbody \xe9\r\n",
			want: "from:  A <a@x.fr>\r\nDATE: x\r\nX-Folded: a\r\n\tb\r\nSubject: caf\xc3\xa9\r\n\r\nbody \xe9\r\n",
		},
		"missing headers are added": {
			in:   "Subject: s\r\n\r\nbody",
			want: date + "From: <app@x.fr>\r\nSubject: s\r\n\r\nbody",
		},
		"full name": {
			edit: func(o *Options) { o.FromFullName = "Mon NAS é" },
			in:   "Date: d\r\n\r\n",
			want: "From: =?utf-8?q?Mon_NAS_=C3=A9?= <app@x.fr>\r\nDate: d\r\n\r\n",
		},
		"sender without domain": {
			from: "root",
			in:   "Date: d\r\n\r\n",
			want: "From: <root>\r\nDate: d\r\n\r\n",
		},
		"From is replaced": {
			edit: func(o *Options) { o.SetFrom = "on" },
			in:   "From: other@x.fr\r\nDate: d\r\n\r\nbody",
			want: "From: <app@x.fr>\r\nDate: d\r\n\r\nbody",
		},
		"no changes to From and Date": {
			edit: func(o *Options) { o.SetFrom, o.SetDate = "off", false },
			in:   "Subject: s\r\n\r\nbody",
			want: "Subject: s\r\n\r\nbody",
		},
		"Bcc is removed": {
			in:   "Date: d\r\nFrom: f\r\nBCC: secret@x.fr,\r\n other@x.fr\r\nTo: t\r\n\r\nBcc: in body\r\n",
			want: "Date: d\r\nFrom: f\r\nTo: t\r\n\r\nBcc: in body\r\n",
		},
		"Bcc is kept": {
			edit: func(o *Options) { o.RemoveBcc = false },
			in:   "Date: d\r\nFrom: f\r\nBcc: b\r\n\r\n",
			want: "Date: d\r\nFrom: f\r\nBcc: b\r\n\r\n",
		},
		"undisclosed recipients": {
			edit: func(o *Options) { o.UndisclosedRecipients = true },
			in:   "Date: d\r\nFrom: f\r\nTo: t\r\nCc: c\r\n\r\n",
			want: "To: undisclosed-recipients:;\r\nDate: d\r\nFrom: f\r\n\r\n",
		},
		"no blank line before the body": {
			in:   "Date: d\r\nFrom: f\r\nBcc: b\r\nHello there\r\nBye\r\n",
			want: "Date: d\r\nFrom: f\r\n\r\nHello there\r\nBye\r\n",
		},
		"no header at all": {
			in:   "Hello\r\n",
			want: date + "From: <app@x.fr>\r\n\r\nHello\r\n",
		},
		"only a header": {
			in:   "Date: d\r\nFrom: f",
			want: "Date: d\r\nFrom: f\r\n\r\n",
		},
		"empty message": {
			want: date + "From: <app@x.fr>\r\n\r\n",
		},
	} {
		t.Run(name, func(t *testing.T) {
			o, from := defaults, "app@x.fr"
			if tc.edit != nil {
				tc.edit(&o)
			}
			if tc.from != "" {
				from = tc.from
			}
			in := []byte(tc.in)
			got, err := o.Prepare(in, "ID1", from, now)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != received+tc.want {
				t.Errorf("got\n%q\nwant\n%q", got, received+tc.want)
			}
			if string(in) != tc.in {
				t.Error("input was modified")
			}
		})
	}
}

func TestPrepareDetectsLoop(t *testing.T) {
	raw := strings.Repeat("Received: by a\r\n", maxHops) + "\r\n"
	if _, err := (Options{}).Prepare([]byte(raw), "ID1", "", now); !errors.Is(err, ErrLoop) {
		t.Errorf("err = %v", err)
	}
}

func TestBounce(t *testing.T) {
	raw, err := Bounce{
		ID: "B1", From: "relay@x.fr", To: "admin@x.fr", Domain: "relay.lan", Upstream: "up:25", Sender: "app@x.fr", Arrival: now,
		Failures: []Failure{{Addr: "bad@y.fr", Status: "5.1.1", Error: "SMTP error 550: no\nsuch user"}},
		Original: []byte("Subject: original\r\n\r\nsecret body"),
	}.Bytes(now)
	if err != nil {
		t.Fatal(err)
	}
	m, err := message.Read(strings.NewReader(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	if ct, params, _ := m.Header.ContentType(); ct != "multipart/report" || params["report-type"] != "delivery-status" {
		t.Errorf("content type = %s %v", ct, params)
	}
	r := m.MultipartReader()
	for _, want := range [][2]string{
		{"text/plain", "<bad@y.fr>:\r\n    SMTP error 550: no such user\r\n"},
		{"message/delivery-status", "Final-Recipient: rfc822; bad@y.fr\r\nAction: failed\r\nStatus: 5.1.1\r\nDiagnostic-Code: smtp; SMTP error 550: no such user\r\n"},
		{"text/rfc822-headers", "Subject: original\r\n"},
	} {
		p, err := r.NextPart()
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(p.Body)
		if ct, _, _ := p.Header.ContentType(); ct != want[0] || !strings.Contains(string(body), want[1]) {
			t.Errorf("part %s = %q, want %q", ct, body, want)
		}
	}
	if strings.Contains(string(raw), "secret body") {
		t.Error("the bounce contains the original body")
	}
}
