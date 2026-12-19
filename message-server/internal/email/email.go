// Package email defines the provider-agnostic sender used by the durable
// worker and the stdlib SMTP implementation. It builds text/plain MIME
// messages only; callers never supply HTML or headers.
package email

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"mime"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"strings"
	"time"
)

// Email is one text/plain message. MessageID is the stable Message-ID token
// (the logical message id for threaded forwards, otherwise the per-job id);
// InReplyTo/References carry optional bounded threading tokens.
type Email struct {
	To         string
	Subject    string
	Text       string
	MessageID  string
	InReplyTo  string
	References []string
}

// Sender delivers one email. Implementations return a sanitized error; the
// worker classifies retryability and never logs payloads.
type Sender interface {
	Send(ctx context.Context, email Email) (string, error)
}

// SendError carries a bounded code and retryability without transport text.
type SendError struct {
	Code      string
	Permanent bool
}

func (e *SendError) Error() string { return e.Code }

const sendTimeout = 30 * time.Second

// sendContext bounds one SMTP send by sendTimeout; a shorter caller deadline
// still wins.
func sendContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, sendTimeout)
}

// SMTPOptions mirrors the validated config.SMTPConfig without importing it.
type SMTPOptions struct {
	Host     string
	Port     int
	Username string
	Password string
	From     string
	TLSMode  string
}

// NewSMTP validates options and returns a sender. tls=none is allowed only for
// a loopback/private relay with authentication disabled.
func NewSMTP(options SMTPOptions) (*SMTPSender, error) {
	host := strings.TrimSpace(options.Host)
	if host == "" {
		return nil, errors.New("SMTP host is required")
	}
	if strings.ContainsAny(host, "/ \t\r\n") {
		return nil, errors.New("SMTP host is invalid")
	}
	if options.Port < 1 || options.Port > 65535 {
		return nil, errors.New("SMTP port is invalid")
	}
	from, err := mail.ParseAddress(strings.TrimSpace(options.From))
	if err != nil || from.Name != "" || from.Address != strings.TrimSpace(options.From) {
		return nil, errors.New("SMTP from must be a bare email address")
	}
	mode := strings.ToLower(strings.TrimSpace(options.TLSMode))
	if mode == "" {
		mode = "starttls"
	}
	switch mode {
	case "starttls", "implicit", "none":
	default:
		return nil, errors.New("SMTP TLS mode must be starttls, implicit, or none")
	}
	if mode == "none" {
		if options.Username != "" || options.Password != "" {
			return nil, errors.New("SMTP authentication requires TLS")
		}
		if !privateHost(host) {
			return nil, errors.New("SMTP TLS none is allowed only for a loopback or private relay")
		}
	}
	return &SMTPSender{
		host:     host,
		port:     options.Port,
		username: options.Username,
		password: options.Password,
		from:     from.Address,
		tlsMode:  mode,
	}, nil
}

func privateHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && (ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast())
}

// SMTPSender sends through a standard SMTP relay.
type SMTPSender struct {
	host     string
	port     int
	username string
	password string
	from     string
	tlsMode  string
}

// Send dials the relay, sends one message, and returns its Message-ID.
func (s *SMTPSender) Send(ctx context.Context, message Email) (string, error) {
	to, err := mail.ParseAddress(strings.TrimSpace(message.To))
	if err != nil || to.Name != "" || to.Address != strings.TrimSpace(message.To) {
		return "", &SendError{Code: "invalid_email", Permanent: true}
	}
	payload, messageID, err := buildMessage(s.from, to.Address, message)
	if err != nil {
		return "", &SendError{Code: "invalid_email", Permanent: true}
	}

	// Bound the send by the 30 s send timeout even when the caller supplies a
	// longer context deadline; an earlier caller deadline still wins.
	ctx, cancel := sendContext(ctx)
	defer cancel()
	deadline, _ := ctx.Deadline()
	dialer := &net.Dialer{Deadline: deadline}
	address := net.JoinHostPort(s.host, fmt.Sprintf("%d", s.port))
	conn, err := dialer.DialContext(ctx, "tcp", address)
	if err != nil {
		return "", classify(err)
	}
	closeConn := true
	defer func() {
		if closeConn {
			_ = conn.Close()
		}
	}()
	// Bound every SMTP read/write (including TLS handshakes) by the same
	// deadline as the dial, so a stalled relay cannot hold a worker forever.
	if err := conn.SetDeadline(deadline); err != nil {
		return "", classify(err)
	}

	tlsConfig := &tls.Config{ServerName: s.host, MinVersion: tls.VersionTLS12}
	if s.tlsMode == "implicit" {
		tlsConn := tls.Client(conn, tlsConfig)
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			return "", &SendError{Code: "tls_error"}
		}
		conn = tlsConn
	}
	client, err := smtp.NewClient(conn, s.host)
	if err != nil {
		return "", classify(err)
	}
	defer func() { _ = client.Close() }()

	if s.tlsMode == "starttls" {
		if ok, _ := client.Extension("STARTTLS"); !ok {
			return "", &SendError{Code: "tls_error"}
		}
		if err := client.StartTLS(tlsConfig); err != nil {
			return "", &SendError{Code: "tls_error"}
		}
	}
	if s.username != "" {
		auth := smtp.PlainAuth("", s.username, s.password, s.host)
		if err := client.Auth(auth); err != nil {
			return "", &SendError{Code: "auth_error", Permanent: isPermanentSMTP(err)}
		}
	}
	if err := client.Mail(s.from); err != nil {
		return "", classify(err)
	}
	if err := client.Rcpt(to.Address); err != nil {
		return "", classify(err)
	}
	writer, err := client.Data()
	if err != nil {
		return "", classify(err)
	}
	if _, err := writer.Write(payload); err != nil {
		_ = writer.Close()
		return "", classify(err)
	}
	if err := writer.Close(); err != nil {
		return "", classify(err)
	}
	if err := client.Quit(); err != nil {
		return "", classify(err)
	}
	closeConn = false
	return messageID, nil
}

func buildMessage(from, to string, message Email) ([]byte, string, error) {
	if strings.ContainsAny(from, "\r\n") || strings.ContainsAny(to, "\r\n") {
		return nil, "", errors.New("header injection")
	}
	if strings.ContainsAny(message.MessageID, "\r\n<>") || message.MessageID == "" {
		return nil, "", errors.New("invalid message id")
	}
	subject, err := encodeHeader(message.Subject)
	if err != nil {
		return nil, "", err
	}
	domain := from
	if at := strings.LastIndex(from, "@"); at >= 0 && at < len(from)-1 {
		domain = from[at+1:]
	}
	if err := validateMessageToken(message.MessageID); err != nil {
		return nil, "", err
	}
	if message.InReplyTo != "" {
		if err := validateMessageToken(message.InReplyTo); err != nil {
			return nil, "", err
		}
	}
	if len(message.References) > maxReferences {
		return nil, "", errors.New("too many reference headers")
	}
	references := make([]string, 0, len(message.References))
	for _, token := range message.References {
		if err := validateMessageToken(token); err != nil {
			return nil, "", err
		}
		references = append(references, fmt.Sprintf("<%s@%s>", token, domain))
	}
	messageID := fmt.Sprintf("<%s@%s>", message.MessageID, domain)

	var body bytes.Buffer
	body.WriteString("From: " + from + "\r\n")
	body.WriteString("To: " + to + "\r\n")
	body.WriteString("Subject: " + subject + "\r\n")
	body.WriteString("Date: " + time.Now().UTC().Format(time.RFC1123Z) + "\r\n")
	body.WriteString("Message-ID: " + messageID + "\r\n")
	if message.InReplyTo != "" {
		body.WriteString("In-Reply-To: <" + message.InReplyTo + "@" + domain + ">\r\n")
	}
	if len(references) > 0 {
		body.WriteString("References: " + strings.Join(references, " ") + "\r\n")
	}
	body.WriteString("MIME-Version: 1.0\r\n")
	body.WriteString("Content-Type: text/plain; charset=utf-8\r\n")
	body.WriteString("Content-Transfer-Encoding: quoted-printable\r\n")
	body.WriteString("\r\n")
	writer := quotedprintable.NewWriter(&body)
	normalized := strings.ReplaceAll(message.Text, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	normalized = strings.ReplaceAll(normalized, "\n", "\r\n")
	if _, err := writer.Write([]byte(normalized)); err != nil {
		return nil, "", err
	}
	if err := writer.Close(); err != nil {
		return nil, "", err
	}
	return body.Bytes(), messageID, nil
}

const maxReferences = 20

func validateMessageToken(token string) error {
	if token == "" || len(token) > 512 {
		return errors.New("invalid message id token")
	}
	for _, r := range token {
		if r <= 0x20 || r == 0x7f || r == '<' || r == '>' || r == '\r' || r == '\n' {
			return errors.New("invalid message id token")
		}
	}
	return nil
}

func encodeHeader(value string) (string, error) {
	if strings.ContainsAny(value, "\r\n") {
		return "", errors.New("header injection")
	}
	if value == "" {
		return "", nil
	}
	ascii := true
	for _, r := range value {
		if r < 0x20 || r > 0x7e {
			ascii = false
			break
		}
	}
	if ascii && len(value) <= 900 {
		return value, nil
	}
	return mime.QEncoding.Encode("utf-8", value), nil
}

// Classify converts a sender error into a bounded code and retry decision.
func Classify(err error) (string, bool) {
	if err == nil {
		return "", false
	}
	classified := classify(err)
	return classified.Code, !classified.Permanent
}

func classify(err error) *SendError {
	var sendErr *SendError
	if errors.As(err, &sendErr) {
		return sendErr
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return &SendError{Code: "timeout"}
	}
	var textErr *textproto.Error
	if errors.As(err, &textErr) {
		return &SendError{Code: fmt.Sprintf("smtp_%d", textErr.Code), Permanent: textErr.Code >= 500}
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return &SendError{Code: "timeout"}
	}
	return &SendError{Code: "network_error"}
}

func isPermanentSMTP(err error) bool {
	var textErr *textproto.Error
	return errors.As(err, &textErr) && textErr.Code >= 500
}
