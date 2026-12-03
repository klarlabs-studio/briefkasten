package smtp

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/mail"
	"strings"
	"sync"
	"testing"

	"go.klarlabs.de/briefkasten/domain"

	"github.com/emersion/go-smtp"
)

// memSMTP captures delivered messages.
type memSMTP struct {
	mu       sync.Mutex
	from     string
	to       []string
	data     string
	failNext bool
	// rejectNextData simulates a temporary failure after reading the body.
	rejectNextData bool
	// rcptErr, when set, is the reply to every RCPT TO.
	rcptErr *smtp.SMTPError
	// attempts counts MAIL FROM commands, i.e. delivery attempts that
	// reached the server.
	attempts int
	// delivered counts messages accepted at end-of-DATA.
	delivered int
}

type memSMTPSession struct{ s *memSMTP }

func (m *memSMTPSession) Reset()        {}
func (m *memSMTPSession) Logout() error { return nil }

func (m *memSMTPSession) Mail(from string, _ *smtp.MailOptions) error {
	m.s.mu.Lock()
	defer m.s.mu.Unlock()
	m.s.attempts++
	if m.s.failNext {
		m.s.failNext = false
		return &smtp.SMTPError{Code: 451, Message: "transient failure"}
	}
	m.s.from = from
	return nil
}

func (m *memSMTPSession) Rcpt(to string, _ *smtp.RcptOptions) error {
	m.s.mu.Lock()
	defer m.s.mu.Unlock()
	if m.s.rcptErr != nil {
		return m.s.rcptErr
	}
	m.s.to = append(m.s.to, to)
	return nil
}

func (m *memSMTPSession) Data(r io.Reader) error {
	raw, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	m.s.mu.Lock()
	defer m.s.mu.Unlock()
	if m.s.rejectNextData {
		m.s.rejectNextData = false
		return &smtp.SMTPError{Code: 451, Message: "queue temporarily unavailable"}
	}
	m.s.data = string(raw)
	m.s.delivered++
	return nil
}

func startSMTPServer(t *testing.T, backend *memSMTP) string {
	t.Helper()
	srv := smtp.NewServer(smtp.BackendFunc(func(*smtp.Conn) (smtp.Session, error) {
		return &memSMTPSession{s: backend}, nil
	}))
	srv.Domain = "localhost"
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return ln.Addr().String()
}

// hangUpAfterDataServer queues the message and drops the connection,
// optionally acknowledging the queue first.
type hangUpAfterDataServer struct {
	addr      string
	ack       bool
	mu        sync.Mutex
	delivered int
}

func startHangUpAfterDataServer(t *testing.T, ack bool) *hangUpAfterDataServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	s := &hangUpAfterDataServer{addr: ln.Addr().String(), ack: ack}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go s.serve(conn)
		}
	}()
	return s
}

func (s *hangUpAfterDataServer) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	r := bufio.NewReader(conn)
	reply := func(line string) { _, _ = io.WriteString(conn, line+"\r\n") }

	reply("220 localhost ESMTP")
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		if !strings.HasPrefix(strings.ToUpper(strings.TrimSpace(line)), "DATA") {
			// EHLO/HELO/MAIL/RCPT all get a bare 250; advertising no
			// extensions keeps the client on the plain command path.
			reply("250 localhost")
			continue
		}
		reply("354 End data with <CR><LF>.<CR><LF>")
		for {
			body, err := r.ReadString('\n')
			if err != nil {
				return
			}
			if strings.TrimRight(body, "\r\n") == "." {
				break
			}
		}
		s.mu.Lock()
		s.delivered++
		s.mu.Unlock()
		if s.ack {
			reply("250 2.0.0 Ok: queued")
		}
		return
	}
}

func TestSMTPSenderDelivers(t *testing.T) {
	backend := &memSMTP{}
	addr := startSMTPServer(t, backend)

	sender, err := NewSender(Config{
		Addr:     addr,
		From:     "Nexa <nexa@local.example>",
		Insecure: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	err = sender.Send(context.Background(), domain.OutboundMessage{
		ID:      "m-7",
		To:      []string{"steuerberater@kanzlei.example"},
		Subject: "Belege 2025",
		Body:    "Anbei die Belege.",
	})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}

	backend.mu.Lock()
	defer backend.mu.Unlock()
	if backend.from != "nexa@local.example" {
		t.Errorf("from = %q", backend.from)
	}
	if len(backend.to) != 1 || backend.to[0] != "steuerberater@kanzlei.example" {
		t.Errorf("to = %v", backend.to)
	}
	for _, want := range []string{"From: Nexa <nexa@local.example>", "Subject: ", "Anbei die Belege."} {
		if !strings.Contains(backend.data, want) {
			t.Errorf("data missing %q:\n%s", want, backend.data)
		}
	}
}

func TestSMTPSenderRetriesTransientFailure(t *testing.T) {
	backend := &memSMTP{failNext: true}
	addr := startSMTPServer(t, backend)

	sender, err := NewSender(Config{Addr: addr, From: "nexa@local.example", Insecure: true})
	if err != nil {
		t.Fatal(err)
	}

	// First MAIL FROM fails transiently; fortify retry should recover.
	err = sender.Send(context.Background(), domain.OutboundMessage{
		ID: "m-8", To: []string{"a@b.c"}, Subject: "x", Body: "y",
	})
	if err != nil {
		t.Fatalf("Send after transient failure: %v", err)
	}
	backend.mu.Lock()
	defer backend.mu.Unlock()
	if backend.data == "" {
		t.Error("message not delivered after retry")
	}
	if backend.attempts != 2 {
		t.Errorf("attempts = %d, want 2 (4xx must be retried once)", backend.attempts)
	}
	if backend.delivered != 1 {
		t.Errorf("delivered = %d, want 1", backend.delivered)
	}
}

func TestSMTPSenderDoesNotRetryPermanentRejection(t *testing.T) {
	backend := &memSMTP{rcptErr: &smtp.SMTPError{Code: 550, Message: "no such user"}}
	addr := startSMTPServer(t, backend)

	sender, err := NewSender(Config{Addr: addr, From: "nexa@local.example", Insecure: true})
	if err != nil {
		t.Fatal(err)
	}

	err = sender.Send(t.Context(), domain.OutboundMessage{
		ID: "m-10", To: []string{"ghost@kanzlei.example"}, Subject: "x", Body: "y",
	})
	if err == nil {
		t.Fatal("permanent rejection: want error")
	}
	if !errors.Is(err, errPermanent) {
		t.Errorf("error not classified permanent: %v", err)
	}

	backend.mu.Lock()
	defer backend.mu.Unlock()
	if backend.attempts != 1 {
		t.Errorf("attempts = %d, want 1 (5xx must not be retried)", backend.attempts)
	}
}

func TestSMTPSenderQuitFailureDoesNotResend(t *testing.T) {
	srv := startHangUpAfterDataServer(t, true)

	sender, err := NewSender(Config{Addr: srv.addr, From: "nexa@local.example", Insecure: true})
	if err != nil {
		t.Fatal(err)
	}

	// The server accepted DATA and then vanished, so QUIT fails. The mail is
	// already the server's responsibility: the send must succeed and must not
	// be attempted again.
	if err := sender.Send(t.Context(), domain.OutboundMessage{
		ID: "m-11", To: []string{"a@b.c"}, Subject: "x", Body: "y",
	}); err != nil {
		t.Errorf("Send with broken QUIT: %v", err)
	}

	srv.mu.Lock()
	defer srv.mu.Unlock()
	if srv.delivered != 1 {
		t.Errorf("delivered = %d, want 1 (QUIT failure must not resend)", srv.delivered)
	}
}

func TestSMTPSenderDoesNotRetryLostFinalReply(t *testing.T) {
	srv := startHangUpAfterDataServer(t, false)
	sender, err := NewSender(Config{Addr: srv.addr, From: "sender@example.com", Insecure: true})
	if err != nil {
		t.Fatal(err)
	}
	err = sender.Send(t.Context(), domain.OutboundMessage{
		ID: "lost-reply", To: []string{"recipient@example.com"}, Subject: "Test", Body: "Body",
	})
	if err == nil || !strings.Contains(err.Error(), "delivery outcome uncertain") {
		t.Errorf("Send error = %v, want uncertain delivery outcome", err)
	}
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if srv.delivered != 1 {
		t.Errorf("server queued %d messages, want 1", srv.delivered)
	}
}

func TestSMTPSenderRetriesExplicitTemporaryDataRejection(t *testing.T) {
	backend := &memSMTP{rejectNextData: true}
	sender, err := NewSender(Config{
		Addr: startSMTPServer(t, backend), From: "sender@example.com", Insecure: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := sender.Send(t.Context(), domain.OutboundMessage{
		ID: "data-rejection", To: []string{"recipient@example.com"}, Subject: "Test", Body: "Body",
	}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	backend.mu.Lock()
	defer backend.mu.Unlock()
	if backend.attempts != 2 || backend.delivered != 1 {
		t.Errorf("SMTP attempted %d and delivered %d, want 2 attempts and 1 delivery", backend.attempts, backend.delivered)
	}
}

func TestClassifyReplyCodes(t *testing.T) {
	tests := []struct {
		name      string
		err       error
		permanent bool
	}{
		{"5xx reply", &smtp.SMTPError{Code: 550, Message: "mailbox unavailable"}, true},
		{"4xx reply", &smtp.SMTPError{Code: 451, Message: "try later"}, false},
		{"wrapped 5xx", fmt.Errorf("smtp send: %w", &smtp.SMTPError{Code: 552, Message: "too big"}), true},
		{"transport error", io.ErrUnexpectedEOF, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := errors.Is(classify(tc.err), errPermanent); got != tc.permanent {
				t.Errorf("permanent = %v, want %v", got, tc.permanent)
			}
			// Whatever the verdict, the original error stays inspectable.
			if !errors.Is(classify(tc.err), tc.err) {
				t.Error("classify dropped the underlying error")
			}
		})
	}
}

func TestSMTPSenderConfigValidation(t *testing.T) {
	if _, err := NewSender(Config{From: "x@y.z"}); err == nil {
		t.Error("missing addr accepted")
	}
	if _, err := NewSender(Config{Addr: "h:25"}); err == nil {
		t.Error("missing from accepted")
	}
}

func TestSMTPSenderUnreachableServerFails(t *testing.T) {
	sender, err := NewSender(Config{Addr: "127.0.0.1:1", From: "x@y.z", Insecure: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := sender.Send(context.Background(), domain.OutboundMessage{
		ID: "m-9", To: []string{"a@b.c"}, Subject: "x", Body: "y",
	}); err == nil {
		t.Error("unreachable server: want error")
	}
}

// The envelope carries every recipient; the message carries only the
// visible ones. A Bcc that reached the rendered message would be shown
// to all the other recipients, which is the one thing the field exists
// to prevent — so the two lists are asserted against each other here,
// on the wire, rather than trusted to agree.
func TestSMTPEnvelopeCarriesBccButTheMessageDoesNot(t *testing.T) {
	backend := &memSMTP{}
	addr := startSMTPServer(t, backend)

	sender, err := NewSender(Config{Addr: addr, From: "nexa@local.example", Insecure: true})
	if err != nil {
		t.Fatal(err)
	}
	err = sender.Send(context.Background(), domain.OutboundMessage{
		ID:      "m-bcc",
		To:      []string{"Visible Person <visible@kanzlei.example>"},
		Cc:      []string{"Copied Person <copied@kanzlei.example>"},
		Bcc:     []string{"Hidden Person <hidden@kanzlei.example>", "quiet@kanzlei.example"},
		Subject: "Belege",
		Body:    "Anbei.",
	})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}

	backend.mu.Lock()
	defer backend.mu.Unlock()

	want := []string{
		"visible@kanzlei.example", "copied@kanzlei.example",
		"hidden@kanzlei.example", "quiet@kanzlei.example",
	}
	if len(backend.to) != len(want) {
		t.Fatalf("RCPT TO = %v, want all %d recipients", backend.to, len(want))
	}
	for i, addr := range want {
		if backend.to[i] != addr {
			t.Errorf("RCPT TO[%d] = %q, want %q", i, backend.to[i], addr)
		}
	}

	for _, hidden := range []string{"hidden@kanzlei.example", "quiet@kanzlei.example", "Bcc:"} {
		if strings.Contains(backend.data, hidden) {
			t.Errorf("delivered message exposes %q — every recipient would see the blind list:\n%s",
				hidden, backend.data)
		}
	}
	msg, err := mail.ReadMessage(strings.NewReader(backend.data))
	if err != nil {
		t.Fatalf("parse delivered message: %v", err)
	}
	to, err := mail.ParseAddress(msg.Header.Get("To"))
	if err != nil || to.Name != "Visible Person" || to.Address != "visible@kanzlei.example" {
		t.Errorf("To header = %q, parsed as %#v, err = %v", msg.Header.Get("To"), to, err)
	}
	cc, err := mail.ParseAddress(msg.Header.Get("Cc"))
	if err != nil || cc.Name != "Copied Person" || cc.Address != "copied@kanzlei.example" {
		t.Errorf("Cc header = %q, parsed as %#v, err = %v", msg.Header.Get("Cc"), cc, err)
	}
}

// The transport names itself, so a derived reply knows the one address
// it must never send to.
func TestSMTPSenderReportsItsOwnAddress(t *testing.T) {
	sender, err := NewSender(Config{Addr: "localhost:25", From: "nexa@local.example", Insecure: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := sender.From(); got != "nexa@local.example" {
		t.Errorf("From() = %q", got)
	}
}
