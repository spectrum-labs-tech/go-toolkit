package smtpmail

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math/big"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	testRcpt     = "rcpt-secret@example.test"
	testPassword = "s3cret-pass-word"
)

// testPKI returns a server certificate for 127.0.0.1 and a pool that trusts it.
func testPKI(t *testing.T) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "smtpmail test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, pool
}

// received is one message the fake server accepted.
type received struct {
	from, rcpt string
	data       string // as sent on the wire, dot-stuffing removed
	bareLF     bool   // a line ended without CR
	stuffed    bool   // the client dot-stuffed a line
	tls        bool
	user, pass string
}

// fakeServer is an in-process SMTP server on 127.0.0.1.
type fakeServer struct {
	ln       net.Listener
	cert     tls.Certificate
	implicit bool
	startTLS bool
	// replies override the default answer to a command: "greeting", "mail", "rcpt", "end".
	replies map[string]string
	// stall makes the server go silent at "greeting" or "data".
	stall string
	done  chan struct{}

	mu            sync.Mutex
	conns         int
	plainAuth     bool // AUTH arrived before TLS
	mailSeen      bool
	messages      []received
	wg            sync.WaitGroup
	closeOnce     sync.Once
	advertiseAuth bool
}

func newFakeServer(t *testing.T, cert tls.Certificate, configure func(*fakeServer)) *fakeServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &fakeServer{ln: ln, cert: cert, done: make(chan struct{}), advertiseAuth: true}
	if configure != nil {
		configure(s)
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			s.mu.Lock()
			s.conns++
			s.mu.Unlock()
			s.wg.Add(1)
			go func() {
				defer s.wg.Done()
				s.serve(conn)
			}()
		}
	}()
	t.Cleanup(func() {
		s.closeOnce.Do(func() { close(s.done) })
		_ = ln.Close()
		s.wg.Wait()
	})
	return s
}

func (s *fakeServer) port() int { return s.ln.Addr().(*net.TCPAddr).Port }

func (s *fakeServer) reply(key, def string) string {
	if r, ok := s.replies[key]; ok {
		return r
	}
	return def
}

func (s *fakeServer) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	tlsCfg := &tls.Config{Certificates: []tls.Certificate{s.cert}, MinVersion: tls.VersionTLS12}
	tlsOn := false
	if s.implicit {
		conn = tls.Server(conn, tlsCfg)
		tlsOn = true
	}
	r := bufio.NewReader(conn)
	write := func(format string, a ...any) { _, _ = fmt.Fprintf(conn, format+"\r\n", a...) }

	if s.stall == "greeting" {
		<-s.done
		return
	}
	write("%s", s.reply("greeting", "220 fake.example.test ESMTP"))
	if strings.HasPrefix(s.reply("greeting", "220"), "5") {
		return
	}
	var cur received
	cur.tls = tlsOn
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		verb, arg, _ := strings.Cut(line, " ")
		switch strings.ToUpper(verb) {
		case "EHLO", "HELO":
			write("250-fake.example.test")
			if s.startTLS && !tlsOn {
				write("250-STARTTLS")
			}
			if s.advertiseAuth {
				write("250-AUTH PLAIN")
			}
			write("250 8BITMIME")
		case "STARTTLS":
			write("220 ready")
			conn = tls.Server(conn, tlsCfg)
			r = bufio.NewReader(conn)
			tlsOn = true
			cur = received{tls: true}
		case "AUTH":
			if !tlsOn {
				s.mu.Lock()
				s.plainAuth = true
				s.mu.Unlock()
			}
			_, b64, _ := strings.Cut(arg, " ")
			raw, _ := base64.StdEncoding.DecodeString(b64)
			parts := strings.Split(string(raw), "\x00")
			if len(parts) == 3 {
				cur.user, cur.pass = parts[1], parts[2]
			}
			write("235 ok")
		case "MAIL":
			s.mu.Lock()
			s.mailSeen = true
			s.mu.Unlock()
			cur.from = between(arg)
			write("%s", s.reply("mail", "250 ok"))
		case "RCPT":
			cur.rcpt = between(arg)
			write("%s", s.reply("rcpt", "250 ok"))
		case "DATA":
			write("354 go")
			var sb strings.Builder
			for {
				l, err := r.ReadString('\n')
				if err != nil {
					return
				}
				if !strings.HasSuffix(l, "\r\n") {
					cur.bareLF = true
				}
				l = strings.TrimRight(l, "\r\n")
				if l == "." {
					break
				}
				if strings.HasPrefix(l, "..") {
					cur.stuffed = true
					l = l[1:]
				}
				sb.WriteString(l + "\r\n")
			}
			if s.stall == "data" {
				<-s.done
				return
			}
			cur.data = sb.String()
			resp := s.reply("end", "250 queued")
			if strings.HasPrefix(resp, "2") {
				s.mu.Lock()
				s.messages = append(s.messages, cur)
				s.mu.Unlock()
			}
			write("%s", resp)
			cur = received{tls: tlsOn, user: cur.user, pass: cur.pass}
		case "QUIT":
			write("221 bye")
			return
		default:
			write("250 ok")
		}
	}
}

func between(s string) string {
	i, j := strings.IndexByte(s, '<'), strings.IndexByte(s, '>')
	if i < 0 || j < i {
		return s
	}
	return s[i+1 : j]
}

func (s *fakeServer) snapshot() (msgs []received, conns int, plainAuth, mailSeen bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]received(nil), s.messages...), s.conns, s.plainAuth, s.mailSeen
}

// client builds a Client for the server that trusts pool.
func (s *fakeServer) client(t *testing.T, pool *x509.CertPool, mode TLSMode, auth bool) *Client {
	t.Helper()
	cfg := Config{Host: "127.0.0.1", Port: s.port(), From: "Notices <noreply@example.test>", TLS: mode,
		Timeout: 5 * time.Second}
	if auth {
		cfg.Username, cfg.Password = "mailer", testPassword
	}
	c, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	c.tlsConfig = &tls.Config{RootCAs: pool}
	c.now = func() time.Time { return time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC) }
	return c
}

func parse(t *testing.T, data string) *mail.Message {
	t.Helper()
	m, err := mail.ReadMessage(strings.NewReader(data))
	if err != nil {
		t.Fatalf("received data does not parse: %v\n%s", err, data)
	}
	return m
}

func qpBody(t *testing.T, r io.Reader) string {
	t.Helper()
	b, err := io.ReadAll(quotedprintable.NewReader(r))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func checkLineLengths(t *testing.T, data string) {
	t.Helper()
	for _, l := range strings.Split(data, "\r\n") {
		if len(l) > 998 {
			t.Errorf("line of %d bytes", len(l))
		}
	}
}

func TestSendPlainText(t *testing.T) {
	t.Parallel()
	cert, pool := testPKI(t)
	srv := newFakeServer(t, cert, nil)
	c := srv.client(t, pool, NoTLS, true)

	long := strings.Repeat("word ", 400)
	body := "Hello, café ✓\r\n.leading dot line\nlone CR\rend\n" + long
	err := c.Send(t.Context(), Message{
		To:      testRcpt,
		Subject: "Votre lien de connexion — café ✓",
		Text:    body,
		Headers: map[string]string{"Auto-Submitted": "auto-generated"},
	})
	if err != nil {
		t.Fatal(err)
	}
	msgs, _, _, _ := srv.snapshot()
	if len(msgs) != 1 {
		t.Fatalf("got %d messages", len(msgs))
	}
	got := msgs[0]
	if got.from != "noreply@example.test" || got.rcpt != testRcpt {
		t.Errorf("envelope = %q -> %q", got.from, got.rcpt)
	}
	if got.user != "mailer" || got.pass != testPassword {
		t.Errorf("credentials = %q/%q", got.user, got.pass)
	}
	if got.bareLF {
		t.Error("a line ended in a bare LF")
	}
	if !got.stuffed {
		t.Error("a line starting with a dot was not dot-stuffed")
	}
	checkLineLengths(t, got.data)
	for _, l := range strings.Split(got.data, "\r\n") {
		if len(l) > 78 && !strings.HasPrefix(l, " ") && !strings.Contains(l, ": ") {
			t.Errorf("body line of %d bytes exceeds 78", len(l))
		}
	}

	m := parse(t, got.data)
	if raw := m.Header.Get("Subject"); !strings.HasPrefix(raw, "=?utf-8?q?") {
		t.Errorf("raw subject %q is not RFC 2047 encoded", raw)
	}
	subj, err := new(mime.WordDecoder).DecodeHeader(m.Header.Get("Subject"))
	if err != nil || subj != "Votre lien de connexion — café ✓" {
		t.Errorf("subject = %q, %v", subj, err)
	}
	if from := m.Header.Get("From"); from != `"Notices" <noreply@example.test>` && from != "Notices <noreply@example.test>" {
		t.Errorf("From = %q", from)
	}
	if m.Header.Get("To") != "<"+testRcpt+">" {
		t.Errorf("To = %q", m.Header.Get("To"))
	}
	if d, err := m.Header.Date(); err != nil || !d.Equal(time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)) {
		t.Errorf("Date = %v, %v", d, err)
	}
	if id := m.Header.Get("Message-ID"); !strings.HasPrefix(id, "<") || !strings.HasSuffix(id, "@example.test>") || len(id) < 20 {
		t.Errorf("Message-ID = %q", id)
	}
	if m.Header.Get("MIME-Version") != "1.0" || m.Header.Get("Auto-Submitted") != "auto-generated" {
		t.Errorf("headers = %v", m.Header)
	}
	if ct := m.Header.Get("Content-Type"); ct != "text/plain; charset=utf-8" {
		t.Errorf("Content-Type = %q", ct)
	}
	if m.Header.Get("Content-Transfer-Encoding") != "quoted-printable" {
		t.Errorf("CTE = %q", m.Header.Get("Content-Transfer-Encoding"))
	}
	want := strings.ReplaceAll(strings.ReplaceAll(body, "\r\n", "\n"), "\r", "\n")
	want = strings.ReplaceAll(want, "\n", "\r\n")
	if gotBody := qpBody(t, m.Body); strings.TrimRight(gotBody, "\r\n") != strings.TrimRight(want, "\r\n") {
		t.Errorf("body mismatch:\n got %q\nwant %q", gotBody, want)
	}
}

func TestSendMultipart(t *testing.T) {
	t.Parallel()
	cert, pool := testPKI(t)
	srv := newFakeServer(t, cert, nil)
	c := srv.client(t, pool, NoTLS, false)

	err := c.Send(t.Context(), Message{
		To:      testRcpt,
		Subject: "Hello",
		Text:    "plain café",
		HTML:    "<p>html café</p>" + strings.Repeat("<b>x</b>", 500),
		ReplyTo: "Support Team <help@example.test>",
	})
	if err != nil {
		t.Fatal(err)
	}
	msgs, _, _, _ := srv.snapshot()
	m := parse(t, msgs[0].data)
	checkLineLengths(t, msgs[0].data)
	if rt := m.Header.Get("Reply-To"); !strings.Contains(rt, "help@example.test") {
		t.Errorf("Reply-To = %q", rt)
	}
	mt, params, err := mime.ParseMediaType(m.Header.Get("Content-Type"))
	if err != nil || mt != "multipart/alternative" {
		t.Fatalf("Content-Type = %q, %v", m.Header.Get("Content-Type"), err)
	}
	mr := multipart.NewReader(m.Body, params["boundary"])
	var types, bodies []string
	for {
		p, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		types = append(types, p.Header.Get("Content-Type"))
		bodies = append(bodies, strings.TrimRight(qpBody(t, p), "\r\n"))
	}
	if len(types) != 2 || types[0] != "text/plain; charset=utf-8" || types[1] != "text/html; charset=utf-8" {
		t.Fatalf("parts = %v", types)
	}
	if bodies[0] != "plain café" || !strings.HasPrefix(bodies[1], "<p>html café</p><b>x</b>") {
		t.Errorf("bodies = %q", bodies)
	}
}

func TestStartTLS(t *testing.T) {
	t.Parallel()
	cert, pool := testPKI(t)
	srv := newFakeServer(t, cert, func(s *fakeServer) { s.startTLS = true })
	c := srv.client(t, pool, StartTLS, true)
	c.from.Name = "Équipe Café"

	if err := c.Send(t.Context(), Message{To: testRcpt, Subject: "Hi", Text: "body"}); err != nil {
		t.Fatal(err)
	}
	msgs, _, plainAuth, _ := srv.snapshot()
	if len(msgs) != 1 || !msgs[0].tls {
		t.Fatalf("messages = %+v", msgs)
	}
	if plainAuth {
		t.Error("AUTH was sent before TLS")
	}
	if msgs[0].user != "mailer" || msgs[0].pass != testPassword {
		t.Errorf("credentials = %q/%q", msgs[0].user, msgs[0].pass)
	}
	m := parse(t, msgs[0].data)
	if strings.Contains(m.Header.Get("From"), "É") {
		t.Errorf("display name is not RFC 2047 encoded: %q", m.Header.Get("From"))
	}
	addr, err := (&mail.AddressParser{}).Parse(m.Header.Get("From"))
	if err != nil || addr.Name != "Équipe Café" {
		t.Errorf("From = %+v, %v", addr, err)
	}
}

func TestImplicitTLS(t *testing.T) {
	t.Parallel()
	cert, pool := testPKI(t)
	srv := newFakeServer(t, cert, func(s *fakeServer) { s.implicit = true })
	c := srv.client(t, pool, ImplicitTLS, true)

	if err := c.Send(t.Context(), Message{To: testRcpt, Subject: "Hi", Text: "body"}); err != nil {
		t.Fatal(err)
	}
	msgs, _, plainAuth, _ := srv.snapshot()
	if len(msgs) != 1 || !msgs[0].tls || plainAuth {
		t.Fatalf("messages = %+v, plainAuth = %v", msgs, plainAuth)
	}
}

func TestStartTLSNotOffered(t *testing.T) {
	t.Parallel()
	cert, pool := testPKI(t)
	srv := newFakeServer(t, cert, nil) // no STARTTLS
	c := srv.client(t, pool, StartTLS, true)

	err := c.Send(t.Context(), Message{To: testRcpt, Subject: "Hi", Text: "body"})
	if err == nil || !strings.Contains(err.Error(), "STARTTLS") {
		t.Fatalf("err = %v, want one naming STARTTLS", err)
	}
	if IsPermanent(err) {
		t.Error("a missing STARTTLS is not a permanent failure of the message")
	}
	msgs, _, plainAuth, mailSeen := srv.snapshot()
	if len(msgs) != 0 || plainAuth || mailSeen {
		t.Errorf("the client went on in plaintext: auth=%v mail=%v", plainAuth, mailSeen)
	}
}

func TestCertificateIsVerified(t *testing.T) {
	t.Parallel()
	cert, _ := testPKI(t)
	for _, mode := range []TLSMode{StartTLS, ImplicitTLS} {
		t.Run(string(mode), func(t *testing.T) {
			t.Parallel()
			srv := newFakeServer(t, cert, func(s *fakeServer) {
				s.startTLS = mode == StartTLS
				s.implicit = mode == ImplicitTLS
			})
			// A client with its default roots does not trust the test certificate.
			c, err := New(Config{Host: "127.0.0.1", Port: srv.port(), From: "noreply@example.test",
				TLS: mode, Username: "u", Password: testPassword, Timeout: 5 * time.Second})
			if err != nil {
				t.Fatal(err)
			}
			err = c.Send(t.Context(), Message{To: testRcpt, Subject: "Hi", Text: "body"})
			if err == nil {
				t.Fatal("an untrusted certificate was accepted")
			}
			msgs, _, plainAuth, mailSeen := srv.snapshot()
			if len(msgs) != 0 || plainAuth || mailSeen {
				t.Error("the client sent after a failed TLS verification")
			}
			if strings.Contains(err.Error(), testPassword) {
				t.Error("the error contains the password")
			}
		})
	}
}

func TestTLSConfigEnforced(t *testing.T) {
	t.Parallel()
	c, err := New(Config{Host: "mail.example.test", From: "noreply@example.test"})
	if err != nil {
		t.Fatal(err)
	}
	c.tlsConfig = &tls.Config{ServerName: "other.example.test", MinVersion: tls.VersionTLS10}
	got := c.tlsClientConfig()
	if got.ServerName != "mail.example.test" || got.MinVersion != tls.VersionTLS12 {
		t.Errorf("ServerName=%q MinVersion=%x", got.ServerName, got.MinVersion)
	}
	c.tlsConfig = nil
	if got := c.tlsClientConfig(); got.MinVersion != tls.VersionTLS12 || got.InsecureSkipVerify {
		t.Errorf("default config = %+v", got)
	}
}

func TestInvalidMessagesNeverConnect(t *testing.T) {
	t.Parallel()
	cert, pool := testPKI(t)
	srv := newFakeServer(t, cert, nil)
	c := srv.client(t, pool, NoTLS, false)
	ok := Message{To: testRcpt, Subject: "Hi", Text: "body"}

	tests := []struct {
		name string
		edit func(*Message)
	}{
		{"CRLF in recipient", func(m *Message) { m.To = "a@example.test\r\nBcc: x@example.test" }},
		{"LF in recipient", func(m *Message) { m.To = "a@example.test\nBcc: x@example.test" }},
		{"recipient with a name", func(m *Message) { m.To = "Name <a@example.test>" }},
		{"two recipients", func(m *Message) { m.To = "a@example.test, b@example.test" }},
		{"non-ASCII recipient", func(m *Message) { m.To = "café@example.test" }},
		{"empty recipient", func(m *Message) { m.To = "" }},
		{"CRLF in subject", func(m *Message) { m.Subject = "Hi\r\nBcc: x@example.test" }},
		{"LF in subject", func(m *Message) { m.Subject = "Hi\nBcc: x@example.test" }},
		{"unicode line separator in subject", func(m *Message) { m.Subject = "Hi Bcc: x" }},
		{"empty subject", func(m *Message) { m.Subject = " " }},
		{"empty text", func(m *Message) { m.Text = "" }},
		{"CRLF in reply-to", func(m *Message) { m.ReplyTo = "a@example.test\r\nBcc: x@example.test" }},
		{"bad reply-to", func(m *Message) { m.ReplyTo = "not an address" }},
		{"CRLF in header value", func(m *Message) { m.Headers = map[string]string{"X-A": "1\r\nBcc: x@example.test"} }},
		{"CRLF in header name", func(m *Message) { m.Headers = map[string]string{"X-A\r\nBcc": "1"} }},
		{"colon in header name", func(m *Message) { m.Headers = map[string]string{"X-A:": "1"} }},
		{"reserved header", func(m *Message) { m.Headers = map[string]string{"bcc": "x@example.test"} }},
		{"reserved reply-to header", func(m *Message) { m.Headers = map[string]string{"Reply-To": "x@example.test"} }},
		{"huge header value", func(m *Message) { m.Headers = map[string]string{"X-A": strings.Repeat("a", 2000)} }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			m := ok
			tt.edit(&m)
			err := c.Send(t.Context(), m)
			if err == nil {
				t.Fatal("the message was accepted")
			}
			if !IsPermanent(err) {
				t.Errorf("err = %v, want a permanent error", err)
			}
		})
	}
	if _, conns, _, _ := srv.snapshot(); conns != 0 {
		t.Errorf("the client connected %d times for invalid messages", conns)
	}
}

func TestErrorClassification(t *testing.T) {
	t.Parallel()
	cert, pool := testPKI(t)
	tests := []struct {
		name      string
		key, resp string
		permanent bool
	}{
		{"unknown recipient", "rcpt", "550 no such user " + testRcpt, true},
		{"mailbox full", "rcpt", "552 over quota", true},
		{"greylisted", "rcpt", "451 try later " + testRcpt, false},
		{"sender refused", "mail", "553 sender not allowed", true},
		{"sender busy", "mail", "421 too many connections", false},
		{"message refused", "end", "554 spam suspected", true},
		{"message deferred", "end", "450 mailbox busy", false},
		{"greeting refused", "greeting", "554 no service", true},
		{"greeting busy", "greeting", "421 shutting down", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			srv := newFakeServer(t, cert, func(s *fakeServer) { s.replies = map[string]string{tt.key: tt.resp} })
			c := srv.client(t, pool, NoTLS, true)
			err := c.Send(t.Context(), Message{To: testRcpt, Subject: "Hi", Text: "body"})
			if err == nil {
				t.Fatal("expected an error")
			}
			if IsPermanent(err) != tt.permanent {
				t.Errorf("IsPermanent = %v, want %v (err: %v)", !tt.permanent, tt.permanent, err)
			}
			for _, secret := range []string{testRcpt, testPassword} {
				if strings.Contains(err.Error(), secret) {
					t.Errorf("error %q contains %q", err, secret)
				}
			}
			code := tt.resp[:3]
			if !strings.Contains(err.Error(), code) {
				t.Errorf("error %q does not carry the reply code %s", err, code)
			}
		})
	}
}

func TestDialFailureIsTemporary(t *testing.T) {
	t.Parallel()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	c, err := New(Config{Host: "127.0.0.1", Port: port, From: "noreply@example.test", TLS: NoTLS})
	if err != nil {
		t.Fatal(err)
	}
	err = c.Send(t.Context(), Message{To: testRcpt, Subject: "Hi", Text: "body"})
	if err == nil || IsPermanent(err) {
		t.Errorf("err = %v, want a temporary error", err)
	}
}

func TestContext(t *testing.T) {
	t.Parallel()
	cert, pool := testPKI(t)
	for _, stall := range []string{"greeting", "data"} {
		t.Run("deadline during "+stall, func(t *testing.T) {
			t.Parallel()
			srv := newFakeServer(t, cert, func(s *fakeServer) { s.stall = stall })
			c := srv.client(t, pool, NoTLS, false)
			ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
			defer cancel()
			start := time.Now()
			err := c.Send(ctx, Message{To: testRcpt, Subject: "Hi", Text: "body"})
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("err = %v, want a deadline error", err)
			}
			if IsPermanent(err) {
				t.Error("a timeout is not permanent")
			}
			if time.Since(start) > 3*time.Second {
				t.Errorf("the send took %v", time.Since(start))
			}
		})
		t.Run("cancel during "+stall, func(t *testing.T) {
			t.Parallel()
			srv := newFakeServer(t, cert, func(s *fakeServer) { s.stall = stall })
			c := srv.client(t, pool, NoTLS, false)
			ctx, cancel := context.WithCancel(t.Context())
			time.AfterFunc(200*time.Millisecond, cancel)
			err := c.Send(ctx, Message{To: testRcpt, Subject: "Hi", Text: "body"})
			if !errors.Is(err, context.Canceled) {
				t.Errorf("err = %v, want a cancellation error", err)
			}
		})
	}
	t.Run("config timeout without a context deadline", func(t *testing.T) {
		t.Parallel()
		srv := newFakeServer(t, cert, func(s *fakeServer) { s.stall = "greeting" })
		c := srv.client(t, pool, NoTLS, false)
		c.cfg.Timeout = 250 * time.Millisecond
		err := c.Send(t.Context(), Message{To: testRcpt, Subject: "Hi", Text: "body"})
		if err == nil || IsPermanent(err) {
			t.Errorf("err = %v, want a temporary error", err)
		}
	})
	t.Run("already cancelled", func(t *testing.T) {
		t.Parallel()
		srv := newFakeServer(t, cert, nil)
		c := srv.client(t, pool, NoTLS, false)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := c.Send(ctx, Message{To: testRcpt, Subject: "Hi", Text: "body"}); !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v", err)
		}
		if _, conns, _, _ := srv.snapshot(); conns != 0 {
			t.Error("connected with a cancelled context")
		}
	})
}

func TestNewValidation(t *testing.T) {
	t.Parallel()
	base := Config{Host: "mail.example.test", Port: 587, From: "Notices <noreply@example.test>"}
	with := func(f func(*Config)) Config { c := base; f(&c); return c }
	tests := []struct {
		name    string
		cfg     Config
		wantErr string // empty: valid
	}{
		{"valid defaults", base, ""},
		{"valid with auth", with(func(c *Config) { c.Username, c.Password = "u", testPassword }), ""},
		{"valid tls", with(func(c *Config) { c.TLS = ImplicitTLS; c.Port = 465 }), ""},
		{"no host", with(func(c *Config) { c.Host = "" }), "host"},
		{"host with a slash", with(func(c *Config) { c.Host = "mail.example.test/x" }), "host"},
		{"bad port", with(func(c *Config) { c.Port = 70000 }), "port"},
		{"negative port", with(func(c *Config) { c.Port = -1 }), "port"},
		{"unknown TLS mode", with(func(c *Config) { c.TLS = "ssl" }), "TLS mode"},
		{"username without password", with(func(c *Config) { c.Username = "u" }), "both"},
		{"password without username", with(func(c *Config) { c.Password = testPassword }), "both"},
		{"bad from", with(func(c *Config) { c.From = "not an address" }), "from"},
		{"empty from", with(func(c *Config) { c.From = "" }), "from"},
		{"CRLF in from", with(func(c *Config) { c.From = "a@example.test\r\nBcc: x@example.test" }), "from"},
		{"negative timeout", with(func(c *Config) { c.Timeout = -time.Second }), "timeout"},
		{"none with credentials to a remote host", with(func(c *Config) { c.TLS = NoTLS; c.Username, c.Password = "u", testPassword }), "credentials"},
		{"none with credentials to localhost", with(func(c *Config) { c.TLS = NoTLS; c.Host = "localhost"; c.Username, c.Password = "u", "p" }), ""},
		{"none with credentials to ::1", with(func(c *Config) { c.TLS = NoTLS; c.Host = "::1"; c.Username, c.Password = "u", "p" }), ""},
		{"none without credentials to a remote host", with(func(c *Config) { c.TLS = NoTLS }), ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c, err := New(tt.cfg)
			if tt.wantErr == "" {
				if err != nil || c == nil {
					t.Fatalf("New: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want one containing %q", err, tt.wantErr)
			}
			if tt.cfg.Password != "" && strings.Contains(err.Error(), tt.cfg.Password) {
				t.Error("the error contains the password")
			}
		})
	}
}

func TestNewDefaults(t *testing.T) {
	t.Parallel()
	tests := []struct {
		mode TLSMode
		port int
		want int
		tls  TLSMode
	}{
		{"", 0, 587, StartTLS},
		{StartTLS, 0, 587, StartTLS},
		{ImplicitTLS, 0, 465, ImplicitTLS},
		{NoTLS, 0, 25, NoTLS},
		{StartTLS, 2525, 2525, StartTLS},
	}
	for _, tt := range tests {
		c, err := New(Config{Host: "mail.example.test", Port: tt.port, TLS: tt.mode, From: "noreply@example.test"})
		if err != nil {
			t.Fatal(err)
		}
		if c.cfg.Port != tt.want || c.cfg.TLS != tt.tls || c.cfg.DialTimeout != DefaultDialTimeout || c.cfg.Timeout != DefaultTimeout {
			t.Errorf("%+v: got %+v", tt, c.cfg)
		}
	}
	c, _ := New(Config{Host: "mail.example.test", From: "Name <noreply@example.test>"})
	if c.From() != "noreply@example.test" {
		t.Errorf("From() = %q", c.From())
	}
}

func TestIsPermanent(t *testing.T) {
	t.Parallel()
	inner := errors.New("x")
	if IsPermanent(nil) || IsPermanent(inner) {
		t.Error("a plain error is not permanent")
	}
	if !IsPermanent(fmt.Errorf("wrapped: %w", &PermanentError{Err: inner})) {
		t.Error("a wrapped PermanentError is permanent")
	}
	if !errors.Is(&PermanentError{Err: inner}, inner) {
		t.Error("PermanentError does not unwrap")
	}
}
