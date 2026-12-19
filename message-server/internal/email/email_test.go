package email

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/textproto"
	"strings"
	"testing"
	"time"
)

func TestBuildMessageHeadersAndEncoding(t *testing.T) {
	payload, messageID, err := buildMessage("noreply@example.com", "alice@example.com", Email{
		To:        "alice@example.com",
		Subject:   "Confirm your email address",
		Text:      "Hello\nWorld",
		MessageID: "job-123",
	})
	if err != nil {
		t.Fatal(err)
	}
	if messageID != "<job-123@example.com>" {
		t.Fatalf("message id = %q", messageID)
	}
	text := string(payload)
	for _, want := range []string{
		"From: noreply@example.com\r\n",
		"To: alice@example.com\r\n",
		"Subject: Confirm your email address\r\n",
		"Message-ID: <job-123@example.com>\r\n",
		"Content-Type: text/plain; charset=utf-8\r\n",
		"Content-Transfer-Encoding: quoted-printable\r\n",
		"\r\nHello\r\nWorld",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("message missing %q:\n%s", want, text)
		}
	}

	// Non-ASCII and long subjects are encoded, never truncated or raw folded.
	longUnicode := strings.Repeat("Café ", 300)
	payload, _, err = buildMessage("noreply@example.com", "alice@example.com", Email{
		To: "alice@example.com", Subject: longUnicode, Text: "Body", MessageID: "job-456",
	})
	if err != nil {
		t.Fatal(err)
	}
	folded := string(payload)
	if strings.Contains(folded, "Café") {
		t.Fatalf("non-ASCII subject was not encoded:\n%s", folded)
	}
	if !strings.Contains(folded, "=?utf-8?") {
		t.Fatalf("encoded word missing:\n%s", folded)
	}
	if strings.Contains(folded, "\nCafé") {
		t.Fatalf("subject not encoded safely:\n%s", folded)
	}

	// Header injection is rejected for every user-controlled value.
	injected := []Email{
		{To: "alice@example.com", Subject: "Hi\r\nBcc: evil@example.com", Text: "x", MessageID: "id"},
		{To: "alice@example.com", Subject: "Hi\nBcc: evil@example.com", Text: "x", MessageID: "id"},
		{To: "alice@example.com", Subject: "Hi", Text: "x", MessageID: "bad\r\nid"},
		{To: "alice@example.com", Subject: "Hi", Text: "x", MessageID: "bad<id>"},
		{To: "alice@example.com", Subject: "Hi", Text: "x", MessageID: ""},
	}
	for i, message := range injected {
		if _, _, err := buildMessage("noreply@example.com", "alice@example.com", message); err == nil {
			t.Fatalf("injected message %d accepted", i)
		}
	}
	if _, _, err := buildMessage("noreply@example.com", "alice@example.com\r\nBcc: x", Email{
		To: "alice@example.com", Subject: "Hi", Text: "x", MessageID: "id",
	}); err == nil {
		t.Fatal("CRLF recipient accepted")
	}
}

func TestNewSMTPValidationAndTLSGuard(t *testing.T) {
	valid := SMTPOptions{
		Host: "127.0.0.1", Port: 25, From: "noreply@example.com", TLSMode: "none",
	}
	if _, err := NewSMTP(valid); err != nil {
		t.Fatalf("valid local relay rejected: %v", err)
	}
	localhost := valid
	localhost.Host = "localhost"
	if _, err := NewSMTP(localhost); err != nil {
		t.Fatalf("localhost relay rejected: %v", err)
	}
	private := valid
	private.Host = "10.1.2.3"
	if _, err := NewSMTP(private); err != nil {
		t.Fatalf("private relay rejected: %v", err)
	}
	cases := []struct {
		name   string
		mutate func(*SMTPOptions)
	}{
		{"missing host", func(o *SMTPOptions) { o.Host = "" }},
		{"bad host", func(o *SMTPOptions) { o.Host = "smtp example.com" }},
		{"bad port", func(o *SMTPOptions) { o.Port = 0 }},
		{"bad from", func(o *SMTPOptions) { o.From = "Name <noreply@example.com>" }},
		{"bad mode", func(o *SMTPOptions) { o.TLSMode = "ssl" }},
		{"tls none public", func(o *SMTPOptions) { o.Host = "smtp.example.com" }},
		{"tls none public IP", func(o *SMTPOptions) { o.Host = "8.8.8.8" }},
		{"tls none with auth", func(o *SMTPOptions) { o.Username = "u"; o.Password = "p" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			options := valid
			tc.mutate(&options)
			if _, err := NewSMTP(options); err == nil {
				t.Fatalf("invalid SMTP options accepted: %+v", options)
			}
		})
	}
	implicit := SMTPOptions{
		Host: "smtp.example.com", Port: 465, From: "noreply@example.com", TLSMode: "implicit",
	}
	if _, err := NewSMTP(implicit); err != nil {
		t.Fatalf("implicit TLS rejected: %v", err)
	}
}

func TestSMTPSendAgainstLocalRelay(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	captured := make(chan string, 1)
	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		reader := textproto.NewReader(bufio.NewReader(conn))
		writer := bufio.NewWriter(conn)
		reply := func(line string) {
			_, _ = writer.WriteString(line + "\r\n")
			_ = writer.Flush()
		}
		reply("220 localhost ESMTP")
		dataMode := false
		var data strings.Builder
		for {
			line, err := reader.ReadLine()
			if err != nil {
				if !errors.Is(err, io.EOF) {
					return
				}
				return
			}
			if dataMode {
				if line == "." {
					dataMode = false
					captured <- data.String()
					reply("250 queued")
					continue
				}
				data.WriteString(line + "\r\n")
				continue
			}
			upper := strings.ToUpper(line)
			switch {
			case strings.HasPrefix(upper, "EHLO"), strings.HasPrefix(upper, "HELO"):
				reply("250-localhost")
				reply("250 OK")
			case strings.HasPrefix(upper, "MAIL FROM:"):
				reply("250 OK")
			case strings.HasPrefix(upper, "RCPT TO:"):
				reply("250 OK")
			case upper == "DATA":
				dataMode = true
				reply("354 end with .")
			case upper == "QUIT":
				reply("221 bye")
				return
			default:
				reply("250 OK")
			}
		}
	}()
	port := listener.Addr().(*net.TCPAddr).Port
	sender, err := NewSMTP(SMTPOptions{
		Host: "127.0.0.1", Port: port, From: "noreply@example.com", TLSMode: "none",
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	messageID, err := sender.Send(ctx, Email{
		To:        "alice@example.com",
		Subject:   "Hello",
		Text:      "Body line\nSecond line",
		MessageID: "job-abc",
	})
	if err != nil {
		t.Fatalf("send: %v", err)
	}
	if messageID != "<job-abc@example.com>" {
		t.Fatalf("message id = %q", messageID)
	}
	select {
	case data := <-captured:
		if !strings.Contains(data, "Subject: Hello") || !strings.Contains(data, "Body line") ||
			!strings.Contains(data, "<job-abc@example.com>") {
			t.Fatalf("relay captured unexpected data:\n%s", data)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("relay did not capture message")
	}
	<-serverDone

	// Invalid recipient is permanent and sanitized.
	if _, err := sender.Send(ctx, Email{
		To: "not-an-address", Subject: "Hi", Text: "x", MessageID: "job-1",
	}); err == nil {
		t.Fatal("invalid recipient accepted")
	} else if code, retry := Classify(err); code != "invalid_email" || retry {
		t.Fatalf("invalid recipient classified as %q retry=%v", code, retry)
	}
}

func TestClassify(t *testing.T) {
	cases := []struct {
		name  string
		err   error
		code  string
		retry bool
	}{
		{"4xx", &textproto.Error{Code: 450, Msg: "try later"}, "smtp_450", true},
		{"5xx", &textproto.Error{Code: 550, Msg: "no such user"}, "smtp_550", false},
		{"timeout", context.DeadlineExceeded, "timeout", true},
		{"generic", fmt.Errorf("dial failed"), "network_error", true},
		{"permanent send error", &SendError{Code: "invalid_email", Permanent: true}, "invalid_email", false},
		{"transient send error", &SendError{Code: "tls_error"}, "tls_error", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, retry := Classify(tc.err)
			if code != tc.code || retry != tc.retry {
				t.Fatalf("Classify(%v) = %q retry=%v, want %q retry=%v", tc.err, code, retry, tc.code, tc.retry)
			}
		})
	}
}

func TestSendContextCapsLongDeadlinesAndHonorsShorterOnes(t *testing.T) {
	started := time.Now()
	ctx, cancel := sendContext(context.Background())
	deadline, ok := ctx.Deadline()
	cancel()
	if !ok {
		t.Fatal("send context has no deadline")
	}
	if remaining := deadline.Sub(started); remaining < 29*time.Second || remaining > 31*time.Second {
		t.Fatalf("default send deadline = %s, want about 30 s", remaining)
	}

	parent, parentCancel := context.WithTimeout(context.Background(), time.Hour)
	defer parentCancel()
	ctx, cancel = sendContext(parent)
	deadline, _ = ctx.Deadline()
	cancel()
	if d := deadline.Sub(started); d < 29*time.Second || d > 31*time.Second {
		t.Fatalf("long parent deadline was not capped at 30 s: %s", d)
	}

	short, shortCancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer shortCancel()
	ctx, cancel = sendContext(short)
	deadline, _ = ctx.Deadline()
	cancel()
	shortDeadline, _ := short.Deadline()
	if !deadline.Equal(shortDeadline) {
		t.Fatalf("send deadline %s != shorter parent deadline %s", deadline, shortDeadline)
	}
}

func TestSMTPSendHonorsContextDeadlineAgainstStalledRelay(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		// Hold the connection open without sending an SMTP greeting.
		defer func() { _ = conn.Close() }()
		buf := make([]byte, 1)
		_, _ = conn.Read(buf)
	}()
	port := listener.Addr().(*net.TCPAddr).Port
	sender, err := NewSMTP(SMTPOptions{
		Host: "127.0.0.1", Port: port, From: "noreply@example.com", TLSMode: "none",
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	started := time.Now()
	_, err = sender.Send(ctx, Email{
		To: "alice@example.com", Subject: "Hello", Text: "Body", MessageID: "stalled-job",
	})
	if err == nil {
		t.Fatal("send to stalled relay succeeded")
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("send ignored context deadline: elapsed %s", elapsed)
	}
	if code, retry := Classify(err); code != "timeout" || !retry {
		t.Fatalf("stalled relay classified as %q retry=%v (%v)", code, retry, err)
	}
}

func TestBuildMessageThreadHeadersBoundedAndValidated(t *testing.T) {
	references := []string{"root-id", "parent-id"}
	payload, messageID, err := buildMessage("noreply@example.com", "alice@example.com", Email{
		To:         "alice@example.com",
		Subject:    "Re: Topic",
		Text:       "Thread body",
		MessageID:  "reply-logical-id",
		InReplyTo:  "parent-id",
		References: references,
	})
	if err != nil {
		t.Fatal(err)
	}
	if messageID != "<reply-logical-id@example.com>" {
		t.Fatalf("message id = %q", messageID)
	}
	text := string(payload)
	for _, want := range []string{
		"Message-ID: <reply-logical-id@example.com>\r\n",
		"In-Reply-To: <parent-id@example.com>\r\n",
		"References: <root-id@example.com> <parent-id@example.com>\r\n",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("threaded email missing %q:\n%s", want, text)
		}
	}
	// Header order: Message-ID before In-Reply-To before References.
	if !(strings.Index(text, "Message-ID:") < strings.Index(text, "In-Reply-To:") &&
		strings.Index(text, "In-Reply-To:") < strings.Index(text, "References:")) {
		t.Fatalf("thread header order unexpected:\n%s", text)
	}

	// Unthreaded messages emit neither optional header.
	plain, _, err := buildMessage("noreply@example.com", "alice@example.com", Email{
		To: "alice@example.com", Subject: "Plain", Text: "Body", MessageID: "job-id",
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(plain), "In-Reply-To:") || strings.Contains(string(plain), "References:") {
		t.Fatalf("unthreaded message emitted thread headers:\n%s", plain)
	}

	// Exactly 20 references are accepted; 21 are rejected.
	okRefs := make([]string, maxReferences)
	for i := range okRefs {
		okRefs[i] = fmt.Sprintf("ref-%d", i)
	}
	if _, _, err := buildMessage("noreply@example.com", "alice@example.com", Email{
		To: "alice@example.com", Subject: "Ok", Text: "Body", MessageID: "reply-id",
		InReplyTo: "ref-19", References: okRefs,
	}); err != nil {
		t.Fatalf("20 references rejected: %v", err)
	}
	if _, _, err := buildMessage("noreply@example.com", "alice@example.com", Email{
		To: "alice@example.com", Subject: "Too many", Text: "Body", MessageID: "reply-id",
		References: append(append([]string(nil), okRefs...), "ref-20"),
	}); err == nil {
		t.Fatal("21 references accepted")
	}

	// Injection/control/whitespace/empty/oversized tokens are rejected in
	// Message-ID, In-Reply-To, and References.
	badTokens := []string{
		"", "bad\r\nid", "bad\nid", "bad id", "bad\tid", "bad<id>", "<id>",
		"bad\x00id", strings.Repeat("a", 513),
	}
	for _, token := range badTokens {
		cases := map[string]Email{
			"message id": {To: "alice@example.com", Subject: "Hi", Text: "x", MessageID: token},
			"reference": {To: "alice@example.com", Subject: "Hi", Text: "x",
				MessageID: "ok-id", InReplyTo: "ok-id", References: []string{"root", token}},
		}
		if token != "" {
			cases["in reply to"] = Email{To: "alice@example.com", Subject: "Hi", Text: "x",
				MessageID: "ok-id", InReplyTo: token}
		}
		for name, message := range cases {
			if _, _, err := buildMessage("noreply@example.com", "alice@example.com", message); err == nil {
				t.Fatalf("%s accepted invalid token %q", name, token)
			}
		}
	}
}
