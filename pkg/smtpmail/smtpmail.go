// Package smtpmail sends an app's own transactional email (sign-in links, notices) through an
// SMTP relay, such as an SMTP provider's. It carries transport only: no templates, no message
// text of its own.
//
// A Client is built from a Config and sends one Message to one recipient at a time. The
// connection is always protected unless the mode is explicitly "none" for a loopback relay:
// STARTTLS (the default) fails when the server does not offer it rather than fall back to
// plaintext, implicit TLS suits port 465, and the server's certificate is verified against the
// host name (TLS 1.2 or later). Credentials are sent only over TLS or to a loopback host.
//
// Errors say whether retrying can help: IsPermanent is true for a 5xx reply and for a message
// that is itself invalid (a bad address, a header with a line break); everything else, such as a
// 4xx reply, a network failure or a timeout, is temporary. Errors never contain the password and
// do not repeat the recipient's address. The package does no logging.
//
// Apps depend on the Sender interface, so tests can substitute a fake.
package smtpmail

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"sort"
	"strconv"
	"strings"
	"time"
)

// TLSMode is how the connection to the server is protected.
type TLSMode string

// The TLS modes.
const (
	// StartTLS upgrades a plain connection (port 587) and fails if the server cannot. It is the
	// default.
	StartTLS TLSMode = "starttls"
	// ImplicitTLS speaks TLS from the first byte (port 465).
	ImplicitTLS TLSMode = "tls"
	// NoTLS sends in the clear. It is for a relay on the same machine, such as a local mail
	// catcher or MTA; credentials are refused unless Host is a loopback name or address.
	NoTLS TLSMode = "none"
)

// Defaults for the zero values of Config.DialTimeout and Config.Timeout.
const (
	DefaultDialTimeout = 10 * time.Second
	DefaultTimeout     = 30 * time.Second
)

// maxHeaderValue bounds one header value, so a line stays well inside the 998-byte limit.
const maxHeaderValue = 900

// Config is an SMTP server and the address mail comes from.
type Config struct {
	Host string
	// Port is the server's port. Zero picks the mode's usual one: 587 for StartTLS, 465 for
	// ImplicitTLS, 25 for NoTLS.
	Port int
	// Username and Password authenticate with PLAIN. Both empty means no authentication.
	Username string
	Password string
	// From is the sender: a bare address, or "Display Name <address>".
	From string
	// TLS is the connection's protection; empty means StartTLS.
	TLS TLSMode
	// DialTimeout bounds opening the connection; zero means DefaultDialTimeout.
	DialTimeout time.Duration
	// Timeout bounds a whole send, dial included, when the context has no sooner deadline; zero
	// means DefaultTimeout.
	Timeout time.Duration
}

// Message is one email to one recipient.
type Message struct {
	// To is one bare address, "user@example.test".
	To      string
	Subject string
	// Text is the plain-text body. It is required.
	Text string
	// HTML is an optional HTML body; with it the message is multipart/alternative.
	HTML string
	// ReplyTo is an optional bare address or "Display Name <address>".
	ReplyTo string
	// Headers are added as given (List-Unsubscribe, Auto-Submitted). A name that is not a valid
	// header name, one the message sets itself (From, To, Subject, Reply-To...) or one that adds
	// recipients, is refused. A value with a line break is refused.
	Headers map[string]string
}

// Sender sends email. *Client implements it; apps take a Sender so a test can pass a fake.
type Sender interface {
	Send(ctx context.Context, m Message) error
}

var _ Sender = (*Client)(nil)

// Client sends through one SMTP server. It is safe for concurrent use; each Send opens its own
// connection.
type Client struct {
	cfg  Config
	from *mail.Address

	// tlsConfig, when set, supplies RootCAs and the like for tests; ServerName and MinVersion are
	// still enforced. Nil means the system roots.
	tlsConfig *tls.Config
	now       func() time.Time
}

// New checks cfg and returns a Client. It does not connect.
func New(cfg Config) (*Client, error) {
	if cfg.Host == "" || strings.ContainsAny(cfg.Host, "\r\n/ \t@") {
		return nil, errors.New("smtpmail: the host is empty or malformed")
	}
	switch cfg.TLS {
	case "":
		cfg.TLS = StartTLS
	case StartTLS, ImplicitTLS, NoTLS:
	default:
		return nil, fmt.Errorf("smtpmail: TLS mode %q is not starttls, tls or none", cfg.TLS)
	}
	if cfg.Port == 0 {
		cfg.Port = map[TLSMode]int{StartTLS: 587, ImplicitTLS: 465, NoTLS: 25}[cfg.TLS]
	}
	if cfg.Port < 1 || cfg.Port > 65535 {
		return nil, fmt.Errorf("smtpmail: port %d is out of range", cfg.Port)
	}
	if (cfg.Username == "") != (cfg.Password == "") {
		return nil, errors.New("smtpmail: set both the username and the password, or neither")
	}
	if strings.ContainsAny(cfg.Username, "\x00\r\n") || strings.ContainsAny(cfg.Password, "\x00\r\n") {
		return nil, errors.New("smtpmail: the credentials contain a control character")
	}
	if cfg.Username != "" && cfg.TLS == NoTLS && !isLoopback(cfg.Host) {
		return nil, errors.New("smtpmail: refusing to send credentials without TLS to a host that is not loopback")
	}
	if cfg.DialTimeout < 0 || cfg.Timeout < 0 {
		return nil, errors.New("smtpmail: a timeout is negative")
	}
	if cfg.DialTimeout == 0 {
		cfg.DialTimeout = DefaultDialTimeout
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = DefaultTimeout
	}
	from, err := parseAddress(cfg.From)
	if err != nil {
		return nil, fmt.Errorf("smtpmail: the from address is not valid: %w", err)
	}
	return &Client{cfg: cfg, from: from, now: time.Now}, nil
}

// From returns the sender's bare address, the envelope sender.
func (c *Client) From() string { return c.from.Address }

// PermanentError is a failure that retrying the same message will not fix: a 5xx reply, or a
// message that is invalid. Use IsPermanent to test for it.
type PermanentError struct{ Err error }

func (e *PermanentError) Error() string { return e.Err.Error() }
func (e *PermanentError) Unwrap() error { return e.Err }

// IsPermanent reports whether err is, or wraps, a PermanentError.
func IsPermanent(err error) bool {
	var pe *PermanentError
	return errors.As(err, &pe)
}

// isLoopback reports whether host names this machine, without resolving anything.
func isLoopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// parseAddress parses a bare address or "Name <address>". The address must be ASCII, as the
// client does not use SMTPUTF8, and carry no line break.
func parseAddress(s string) (*mail.Address, error) {
	if strings.ContainsAny(s, "\r\n\x00") {
		return nil, errors.New("it contains a line break")
	}
	a, err := mail.ParseAddress(s)
	if err != nil {
		return nil, errors.New("it is not an email address")
	}
	for i := 0; i < len(a.Address); i++ {
		if a.Address[i] >= 0x80 {
			return nil, errors.New("a non-ASCII address is not supported")
		}
	}
	return a, nil
}

// plainAuth is PLAIN authentication. The client calls it only over TLS or to a loopback host, a
// rule New and Send enforce, so unlike net/smtp's PlainAuth it does not ask again.
type plainAuth struct{ user, pass string }

func (a plainAuth) Start(*smtp.ServerInfo) (string, []byte, error) {
	return "PLAIN", []byte("\x00" + a.user + "\x00" + a.pass), nil
}

func (a plainAuth) Next(_ []byte, more bool) ([]byte, error) {
	if more {
		return nil, errors.New("unexpected server challenge")
	}
	return nil, nil
}

// Send delivers m. The context bounds the dial and the whole exchange: its deadline (or
// Config.Timeout, if sooner) is set on the connection, and cancelling it closes the connection.
// After the server has accepted the message a failure to say goodbye is not an error, so a
// caller never sends a delivered message twice.
func (c *Client) Send(ctx context.Context, m Message) error {
	raw, rcpt, err := c.build(m)
	if err != nil {
		return &PermanentError{Err: err}
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("smtpmail: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, c.cfg.Timeout)
	defer cancel()
	deadline, _ := ctx.Deadline()

	// fail turns an error from stage into the package's error: the context's own error when it
	// ended the exchange, a classified reply, or a wrapped network error.
	fail := func(stage string, err error) error {
		cerr := ctx.Err()
		var ne net.Error
		if cerr == nil && errors.As(err, &ne) && ne.Timeout() && !time.Now().Before(deadline) {
			// The connection's deadline can fire a moment before the context notices.
			cerr = context.DeadlineExceeded
		}
		if cerr != nil {
			return fmt.Errorf("smtpmail: %s: %w", stage, cerr)
		}
		var te *textproto.Error
		if errors.As(err, &te) {
			msg := c.redact(te.Msg, rcpt)
			e := fmt.Errorf("smtpmail: %s: server replied %d %s", stage, te.Code, msg)
			if te.Code >= 500 {
				return &PermanentError{Err: e}
			}
			return e
		}
		return fmt.Errorf("smtpmail: %s: %s", stage, c.redact(err.Error(), rcpt))
	}

	addr := net.JoinHostPort(c.cfg.Host, strconv.Itoa(c.cfg.Port))
	dctx, dcancel := context.WithTimeout(ctx, c.cfg.DialTimeout)
	var d net.Dialer
	conn, err := d.DialContext(dctx, "tcp", addr)
	dcancel()
	if err != nil {
		return fail("connect", err)
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	if err := conn.SetDeadline(deadline); err != nil {
		_ = conn.Close()
		return fail("connect", err)
	}

	nc := conn
	if c.cfg.TLS == ImplicitTLS {
		tc := tls.Client(conn, c.tlsClientConfig())
		if err := tc.HandshakeContext(ctx); err != nil {
			_ = conn.Close()
			return fail("tls", err)
		}
		nc = tc
	}
	cl, err := smtp.NewClient(nc, c.cfg.Host)
	if err != nil {
		_ = nc.Close()
		return fail("greeting", err)
	}
	defer func() { _ = cl.Close() }()

	if c.cfg.TLS == StartTLS {
		if ok, _ := cl.Extension("STARTTLS"); !ok {
			return errors.New("smtpmail: the server does not offer STARTTLS")
		}
		if err := cl.StartTLS(c.tlsClientConfig()); err != nil {
			return fail("starttls", err)
		}
	}
	if c.cfg.Username != "" {
		// Reached only over TLS, or in NoTLS mode, which New allowed only for a loopback host.
		if ok, _ := cl.Extension("AUTH"); !ok {
			return errors.New("smtpmail: the server does not offer authentication")
		}
		if err := cl.Auth(plainAuth{c.cfg.Username, c.cfg.Password}); err != nil {
			return fail("auth", err)
		}
	}
	if err := cl.Mail(c.from.Address); err != nil {
		return fail("mail from", err)
	}
	if err := cl.Rcpt(rcpt); err != nil {
		return fail("rcpt to", err)
	}
	w, err := cl.Data()
	if err != nil {
		return fail("data", err)
	}
	if _, err := w.Write(raw); err != nil {
		return fail("write message", err)
	}
	if err := w.Close(); err != nil {
		return fail("end message", err)
	}
	_ = cl.Quit()
	return nil
}

// redact removes the password and the recipient from text a server or the network produced.
func (c *Client) redact(s, rcpt string) string {
	if c.cfg.Password != "" {
		s = strings.ReplaceAll(s, c.cfg.Password, "[redacted]")
	}
	return strings.ReplaceAll(s, rcpt, "[recipient]")
}

// tlsClientConfig returns the TLS settings: certificate checked against Host, TLS 1.2 or later.
func (c *Client) tlsClientConfig() *tls.Config {
	var cfg *tls.Config
	if c.tlsConfig != nil {
		cfg = c.tlsConfig.Clone()
	} else {
		cfg = &tls.Config{}
	}
	cfg.ServerName = c.cfg.Host
	if cfg.MinVersion < tls.VersionTLS12 {
		cfg.MinVersion = tls.VersionTLS12
	}
	return cfg
}

// reserved are the headers build sets itself, and those that would add recipients or redirect
// bounces; Message.Headers may not set them.
var reserved = map[string]bool{
	"from": true, "to": true, "cc": true, "bcc": true, "subject": true, "date": true,
	"message-id": true, "mime-version": true, "content-type": true,
	"content-transfer-encoding": true, "return-path": true, "sender": true, "reply-to": true,
}

// validName reports whether name is a header field name (RFC 5322 section 3.6.8: printable ASCII
// but the colon).
func validName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		if ch := name[i]; ch < 33 || ch > 126 || ch == ':' {
			return false
		}
	}
	return true
}

// headerValue checks value for a line break or other control character and encodes non-ASCII
// text as RFC 2047 words.
func headerValue(name, value string) (string, error) {
	for _, r := range value {
		if r < 0x20 && r != '\t' || r == 0x7f || r == ' ' || r == ' ' {
			return "", fmt.Errorf("the %s header contains a line break or control character", name)
		}
	}
	if len(value) > maxHeaderValue {
		return "", fmt.Errorf("the %s header is too long", name)
	}
	return mime.QEncoding.Encode("utf-8", value), nil
}

// build returns the message as sent over the wire (CRLF line endings, before dot-stuffing) and
// the recipient's bare address.
func (c *Client) build(m Message) ([]byte, string, error) {
	to, err := parseAddress(m.To)
	if err != nil || to.Name != "" || to.Address != strings.TrimSpace(m.To) {
		return nil, "", errors.New("smtpmail: the recipient is not one bare ASCII address")
	}
	if strings.TrimSpace(m.Subject) == "" {
		return nil, "", errors.New("smtpmail: the subject is empty")
	}
	if m.Text == "" {
		return nil, "", errors.New("smtpmail: the plain-text body is empty")
	}

	var b bytes.Buffer
	var herr error
	header := func(name, value string) {
		if herr != nil {
			return
		}
		v, err := headerValue(name, value)
		if err != nil {
			herr = fmt.Errorf("smtpmail: %w", err)
			return
		}
		b.WriteString(name + ": " + v + "\r\n")
	}

	contentType := "text/plain; charset=utf-8"
	boundary := ""
	if m.HTML != "" {
		boundary = multipart.NewWriter(io.Discard).Boundary()
		contentType = `multipart/alternative; boundary="` + boundary + `"`
	}

	header("From", c.from.String())
	header("To", to.String())
	if m.ReplyTo != "" {
		rt, err := parseAddress(m.ReplyTo)
		if err != nil {
			return nil, "", fmt.Errorf("smtpmail: the reply-to address is not valid: %w", err)
		}
		header("Reply-To", rt.String())
	}
	header("Subject", m.Subject)
	header("Date", c.now().UTC().Format(time.RFC1123Z))
	header("Message-ID", "<"+strings.ToLower(rand.Text())+"@"+c.from.Address[strings.LastIndexByte(c.from.Address, '@')+1:]+">")
	header("MIME-Version", "1.0")
	names := make([]string, 0, len(m.Headers))
	for name := range m.Headers {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if !validName(name) {
			return nil, "", fmt.Errorf("smtpmail: the header name %q is not valid", name)
		}
		if reserved[strings.ToLower(name)] {
			return nil, "", fmt.Errorf("smtpmail: the header %q is set by the message itself", name)
		}
		header(name, m.Headers[name])
	}
	if herr != nil {
		return nil, "", herr
	}

	if boundary == "" {
		b.WriteString("Content-Type: " + contentType + "\r\n")
		b.WriteString("Content-Transfer-Encoding: quoted-printable\r\n\r\n")
		if err := writeQP(&b, m.Text); err != nil {
			return nil, "", err
		}
		return b.Bytes(), to.Address, nil
	}

	b.WriteString("Content-Type: " + contentType + "\r\n\r\n")
	mw := multipart.NewWriter(&b)
	if err := mw.SetBoundary(boundary); err != nil {
		return nil, "", err
	}
	for _, part := range []struct{ typ, body string }{{"text/plain", m.Text}, {"text/html", m.HTML}} {
		pw, err := mw.CreatePart(textproto.MIMEHeader{
			"Content-Type":              {part.typ + "; charset=utf-8"},
			"Content-Transfer-Encoding": {"quoted-printable"},
		})
		if err != nil {
			return nil, "", err
		}
		if err := writeQP(pw, part.body); err != nil {
			return nil, "", err
		}
	}
	if err := mw.Close(); err != nil {
		return nil, "", err
	}
	return b.Bytes(), to.Address, nil
}

// writeQP writes body as quoted-printable with CRLF line breaks, so no line is long and a lone
// CR or LF in the body cannot make a bare line ending.
func writeQP(w io.Writer, body string) error {
	body = strings.ReplaceAll(body, "\r\n", "\n")
	body = strings.ReplaceAll(body, "\r", "\n")
	qp := quotedprintable.NewWriter(w)
	if _, err := qp.Write([]byte(body)); err != nil {
		return err
	}
	return qp.Close()
}
