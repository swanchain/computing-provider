package alerts

import (
	"bufio"
	"bytes"
	"io"
	"mime"
	"mime/multipart"
	"net/mail"
	"net/textproto"
	"strings"
	"testing"
	"time"

	"github.com/swanchain/computing-provider-v2/conf"
)

func renderTestEvent(e Event) string {
	s := &emailSender{cfg: conf.Email{From: "a@b.c", To: []string{"d@e.f"}}, nodeName: "cp-01"}
	return s.compose(e)
}

type mailPart struct{ contentType, body string }

// parseMail reads a composed message the way a mail client would: through
// SMTP's dot-encoding, then as MIME, with each part decoded.
func parseMail(t *testing.T, raw string) (mail.Header, []mailPart) {
	t.Helper()
	var wire bytes.Buffer
	dw := textproto.NewWriter(bufio.NewWriter(&wire)).DotWriter()
	io.WriteString(dw, raw)
	dw.Close()
	msg, err := mail.ReadMessage(textproto.NewReader(bufio.NewReader(&wire)).DotReader())
	if err != nil {
		t.Fatalf("not a parseable message: %v", err)
	}
	mt, params, err := mime.ParseMediaType(msg.Header.Get("Content-Type"))
	if err != nil || mt != "multipart/alternative" {
		t.Fatalf("content type %q: %v", msg.Header.Get("Content-Type"), err)
	}
	var parts []mailPart
	mr := multipart.NewReader(msg.Body, params["boundary"])
	for {
		p, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("reading parts: %v", err)
		}
		body, _ := io.ReadAll(p) // quoted-printable is decoded by the reader
		ct, _, _ := mime.ParseMediaType(p.Header.Get("Content-Type"))
		parts = append(parts, mailPart{ct, string(body)})
	}
	return msg.Header, parts
}

// partsOf returns the decoded text and HTML parts of a composed message.
func partsOf(t *testing.T, raw string) (text, htmlBody string) {
	t.Helper()
	_, parts := parseMail(t, raw)
	if len(parts) != 2 || parts[0].contentType != "text/plain" || parts[1].contentType != "text/html" {
		t.Fatalf("want text/plain then text/html, got %+v", parts)
	}
	return parts[0].body, parts[1].body
}

// Text in an alert can come from the hub. A line repeating the MIME boundary
// used to start a part of its own, carrying HTML that was never escaped.
func TestBodyTextCannotStartAMIMEPart(t *testing.T) {
	probe := renderTestEvent(Event{Event: "x", Severity: SeverityInfo, Message: "m", Timestamp: time.Now()})
	_, params, _ := mime.ParseMediaType(strings.SplitN(strings.SplitN(probe, "Content-Type: ", 2)[1], "\r\n", 2)[0])
	injected := "hello\n--" + params["boundary"] + "\nContent-Type: text/html\n\n<a href=\"http://x.example\">click</a>\n" +
		"--cp-alert-boundary-8f2a1c\nContent-Type: text/html\n\n<a href=\"http://y.example\">click</a>"
	m := renderTestEvent(Event{Event: "hub_notice", Severity: SeverityWarning, Message: injected, Timestamp: time.Now()})

	text, htmlBody := partsOf(t, m)
	if !strings.Contains(text, "<a href=") {
		t.Error("the text part should carry the message verbatim")
	}
	if strings.Contains(htmlBody, "<a href") {
		t.Error("unescaped markup reached the HTML part")
	}
	if a, b := newBoundary(), newBoundary(); a == b {
		t.Error("boundaries repeat between messages")
	}
}

// A model ID or event from the hub ends up in the Subject; a line break in it
// would end that header and start one of the sender's choosing.
func TestSubjectCannotGainHeaders(t *testing.T) {
	m := renderTestEvent(Event{
		Event: "model_unhealthy", Severity: SeverityCritical, Message: "x",
		ModelID:   "org/m\r\nBcc: victim@example.com\r\nX-Injected: 1",
		Timestamp: time.Now(),
	})
	h, _ := parseMail(t, m)
	if h.Get("Bcc") != "" || h.Get("X-Injected") != "" {
		t.Fatalf("headers were injected: %v", h)
	}
	if !strings.Contains(h.Get("Subject"), "[cp-01] CRITICAL: model_unhealthy") {
		t.Errorf("subject = %q", h.Get("Subject"))
	}
}

// A notice pushed from Swan Inference carries a message and details chosen
// remotely. Rendering those into markup unescaped would put attacker-chosen
// HTML in the operator's mail client.
func TestHTMLPartEscapesRemotelySuppliedText(t *testing.T) {
	m := renderTestEvent(Event{
		Event:     "hub_notice",
		Severity:  SeverityWarning,
		Message:   `<img src=x onerror="alert(1)">`,
		Details:   map[string]string{"<b>key</b>": `</td><script>alert(2)</script>`},
		Models:    []ModelRow{{Model: `<script>a</script>`, Status: StatusFail, Message: `<i>b</i>`}},
		Checks:    []CheckRow{{Name: `<u>c</u>`, Status: StatusWarn, Message: `<em>d</em>`}},
		Timestamp: time.Unix(1750000000, 0).UTC(),
	})
	// Only the HTML part. The plain-text part carries the raw characters, which
	// is correct there — text/plain is not markup.
	_, htmlPart := partsOf(t, m)
	// The escape turns "<" into "&lt;", so no tag can form. Substrings like
	// "onerror=" survive inside the escaped text and are inert there — what
	// matters is that no opening bracket does.
	for _, raw := range []string{"<script", "<img", "<u>c</u>", "<em>d</em>", "<i>b</i>", "</td><script"} {
		if strings.Contains(htmlPart, raw) {
			t.Errorf("unescaped %q reached the HTML part", raw)
		}
	}
	if !strings.Contains(htmlPart, "&lt;script&gt;") {
		t.Error("expected the script tag to appear escaped in the HTML part")
	}
}

// Alerts are read in terminals and on phones, and scored by filters. An
// HTML-only operational mail is unreadable in some of those.
func TestMessageIsMultipartWithAPlainTextPart(t *testing.T) {
	m := renderTestEvent(Event{
		Event: "startup_check", Severity: SeverityInfo, Message: "Provider started.",
		Checks:    []CheckRow{{Name: "daemon", Status: StatusPass, Message: "responding"}},
		Models:    []ModelRow{{Model: "org/a", Status: StatusPass, Message: "served a request in 12 ms"}},
		Timestamp: time.Unix(1750000000, 0).UTC(),
	})
	if !strings.Contains(m, "MIME-Version: 1.0") {
		t.Error("missing MIME-Version")
	}
	// The text part must carry the same information, not a stub.
	textPart, _ := partsOf(t, m)
	for _, want := range []string{"daemon", "responding", "org/a", "served a request"} {
		if !strings.Contains(textPart, want) {
			t.Errorf("plain-text part missing %q", want)
		}
	}
}

// Colour alone carries nothing for a colour-blind reader and nothing at all in
// the text part, so every row must be marked with a glyph too.
func TestEveryRowCarriesAGlyphNotJustColour(t *testing.T) {
	m := renderTestEvent(Event{
		Event: "selfcheck_failed", Severity: SeverityCritical, Message: "problems",
		Checks: []CheckRow{
			{Name: "ok-check", Status: StatusPass},
			{Name: "warn-check", Status: StatusWarn},
			{Name: "fail-check", Status: StatusFail},
		},
		Timestamp: time.Unix(1750000000, 0).UTC(),
	})
	text, htmlBody := partsOf(t, m)
	for _, glyph := range []string{"✅", "⚠️", "❌"} {
		if !strings.Contains(text, glyph) || !strings.Contains(htmlBody, glyph) {
			t.Errorf("missing status glyph %q", glyph)
		}
	}
}

// Existing filters point at the severity word; the glyph is additive.
func TestSubjectKeepsTheSeverityWord(t *testing.T) {
	m := renderTestEvent(Event{Event: "model_unhealthy", Severity: SeverityCritical, Message: "x", Timestamp: time.Now()})
	if !strings.Contains(m, "[cp-01] CRITICAL: model_unhealthy") {
		t.Errorf("subject lost the severity word:\n%s", m[:200])
	}
	if !strings.Contains(m, "❌") {
		t.Error("subject should also carry a glyph")
	}
}

// Ranging a map put details in a different order in every mail, which makes two
// alerts impossible to compare by eye.
func TestDetailsAreOrdered(t *testing.T) {
	m := renderTestEvent(Event{
		Event: "x", Severity: SeverityInfo, Message: "m",
		Details:   map[string]string{"zebra": "1", "alpha": "2", "middle": "3"},
		Timestamp: time.Now(),
	})
	a, mid, z := strings.Index(m, "alpha"), strings.Index(m, "middle"), strings.Index(m, "zebra")
	if !(a < mid && mid < z) {
		t.Errorf("details not sorted: alpha=%d middle=%d zebra=%d", a, mid, z)
	}
}
