// Package smtp is the SMTP outbound transport (go-smtp), fortify-wrapped.
package smtp

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/mail"
	"strings"
	"time"
	"unicode"

	"go.klarlabs.de/briefkasten/domain"
	"go.klarlabs.de/briefkasten/infrastructure/auth"

	"github.com/emersion/go-sasl"
	"github.com/emersion/go-smtp"
	"go.klarlabs.de/fortify/retry"
	"go.klarlabs.de/fortify/timeout"
)

// Config configures an Sender.
type Config struct {
	// Addr is the SMTP server address (host:port). Required.
	Addr string
	// From is the envelope and header sender. Required.
	From string
	// Username and Password authenticate via SASL PLAIN when set.
	Username string
	Password string
	// ImplicitTLS dials TLS directly (port 465 style). Default is
	// STARTTLS on a plain connection (port 587 style).
	ImplicitTLS bool
	// Insecure skips TLS entirely. For tests and local servers only.
	Insecure bool
	// TLSConfig optionally overrides the TLS client configuration.
	TLSConfig *tls.Config
	// OAuth2 switches authentication from SASL PLAIN to
	// XOAUTH2/OAUTHBEARER.
	OAuth2 *auth.OAuth2Settings
}

// errPermanent stops automatic retries after a definitive rejection,
// a local validation failure, or an uncertain delivery outcome.
var errPermanent = errors.New("permanent failure")

// permanent tags err as non-retryable.
func permanent(err error) error {
	return fmt.Errorf("%w: %w", errPermanent, err)
}

// classify tags 5xx SMTP replies as permanent. 4xx replies and transport
// errors stay retryable — RFC 5321 reserves 4xx for "come back later".
func classify(err error) error {
	var reply *smtp.SMTPError
	if errors.As(err, &reply) && reply.Code >= 500 && reply.Code < 600 {
		return permanent(err)
	}
	return err
}

// Sender delivers outbound messages over SMTP (go-smtp), wrapped in
// fortify resilience: per-attempt timeout and exponential-backoff retry —
// transient SMTP failures (451) recover without reaching the outbox's
// failed state, while permanent rejections and faults raised after the
// server took the message never cause a second delivery.
type Sender struct {
	cfg          Config
	envelopeFrom string
	rt           retry.Retry[any]
	to           timeout.Timeout[any]
}

// NewSender validates the config and builds the sender.
func NewSender(cfg Config) (*Sender, error) {
	if cfg.Addr == "" {
		return nil, errors.New("smtp: Addr is required")
	}
	if cfg.From == "" {
		return nil, errors.New("smtp: From is required")
	}
	if err := domain.ValidateAddress(cfg.From); err != nil {
		return nil, fmt.Errorf("smtp: %w", err)
	}
	from, err := mail.ParseAddress(cfg.From)
	if err != nil {
		return nil, fmt.Errorf("smtp: %w", err)
	}
	return &Sender{
		cfg:          cfg,
		envelopeFrom: envelopeAddress(from.Address),
		rt: retry.New[any](retry.Config{
			MaxAttempts:        3,
			InitialDelay:       200 * time.Millisecond,
			NonRetryableErrors: []error{errPermanent},
			Jitter:             true,
		}),
		to: timeout.New[any](timeout.Config{}),
	}, nil
}

// Send delivers the message, retrying transient failures.
func (s *Sender) Send(ctx context.Context, msg domain.OutboundMessage) error {
	if err := msg.Validate(); err != nil {
		return err
	}
	_, err := s.rt.Execute(ctx, func(ctx context.Context) (any, error) {
		var accepted bool
		var deliveryErr error
		_, err := s.to.Execute(ctx, 30*time.Second, func(ctx context.Context) (any, error) {
			accepted, deliveryErr = s.deliver(ctx, msg)
			return nil, deliveryErr
		})
		// The timeout wrapper can replace the result after deliver returns.
		// Preserve acceptance and non-retryable failures across that boundary.
		if accepted {
			return nil, nil
		}
		if errors.Is(deliveryErr, errPermanent) {
			return nil, deliveryErr
		}
		return nil, err
	})
	return err
}

// deliver runs one delivery attempt. The bool reports whether the server
// acknowledged the message; once it is true the send is finished and must
// never be attempted again, whatever happens afterwards.
func (s *Sender) deliver(ctx context.Context, msg domain.OutboundMessage) (bool, error) {
	// Render first: an unrenderable message fails the same way every time,
	// and there is no reason to open a connection to find that out.
	raw, err := domain.RenderRFC5322(s.cfg.From, msg, time.Now())
	if err != nil {
		return false, fmt.Errorf("smtp render: %w", permanent(err))
	}

	c, err := s.dial()
	if err != nil {
		return false, fmt.Errorf("smtp dial %s: %w", s.cfg.Addr, err)
	}
	defer func() { _ = c.Close() }()

	if s.cfg.OAuth2 != nil {
		host, port := auth.SplitHostPort(s.cfg.Addr, 587)
		saslAuth, err := s.cfg.OAuth2.SASLClient(ctx, s.cfg.Username, host, port)
		if err != nil {
			return false, err
		}
		if err := c.Auth(saslAuth); err != nil {
			return false, fmt.Errorf("smtp auth: %w", classify(err))
		}
	} else if s.cfg.Username != "" {
		plainAuth := sasl.NewPlainClient("", s.cfg.Username, s.cfg.Password)
		if err := c.Auth(plainAuth); err != nil {
			return false, fmt.Errorf("smtp auth: %w", classify(err))
		}
	}

	if err := s.submit(ctx, c, msg.Recipients(), raw); err != nil {
		return false, err
	}

	// Past here the server has taken responsibility for the message. QUIT is
	// courtesy teardown: a connection lost while saying goodbye tells us
	// nothing about the delivery, and reporting it would send the mail again.
	_ = c.Quit()
	return true, nil
}

func (s *Sender) submit(ctx context.Context, c *smtp.Client, recipients []string, raw []byte) error {
	// Match SendMail's SMTPUTF8 negotiation for non-ASCII envelope addresses.
	nonASCII := func(r rune) bool { return r > unicode.MaxASCII }
	opts := &smtp.MailOptions{UTF8: strings.ContainsFunc(s.envelopeFrom, nonASCII)}
	for _, address := range recipients {
		opts.UTF8 = opts.UTF8 || strings.ContainsFunc(address, nonASCII)
	}
	if err := c.Mail(s.envelopeFrom, opts); err != nil {
		return fmt.Errorf("smtp MAIL FROM: %w", classify(err))
	}
	for _, address := range recipients {
		if err := c.Rcpt(envelopeAddress(address), nil); err != nil {
			return fmt.Errorf("smtp RCPT TO: %w", classify(err))
		}
	}
	data, err := c.Data()
	if err != nil {
		return fmt.Errorf("smtp DATA: %w", classify(err))
	}
	if _, err := data.Write(raw); err != nil {
		return fmt.Errorf("smtp write body: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if deadline, ok := ctx.Deadline(); ok {
		c.SubmissionTimeout = time.Until(deadline)
	}
	if err := data.Close(); err != nil {
		var reply *smtp.SMTPError
		if errors.As(err, &reply) && reply.Code >= 400 && reply.Code < 600 {
			return fmt.Errorf("smtp end of DATA: %w", classify(err))
		}
		// The peer may have queued the message before its final reply was lost.
		return permanent(fmt.Errorf("smtp delivery outcome uncertain after end of DATA: %w", err))
	}
	return nil
}

// envelopeAddress restores quotes around local parts that require them.
// go-smtp supplies the angle brackets when writing MAIL FROM and RCPT TO.
func envelopeAddress(address string) string {
	return strings.TrimSuffix(strings.TrimPrefix((&mail.Address{Address: address}).String(), "<"), ">")
}

func (s *Sender) dial() (*smtp.Client, error) {
	switch {
	case s.cfg.Insecure:
		return smtp.Dial(s.cfg.Addr)
	case s.cfg.ImplicitTLS:
		return smtp.DialTLS(s.cfg.Addr, s.cfg.TLSConfig)
	default:
		return smtp.DialStartTLS(s.cfg.Addr, s.cfg.TLSConfig)
	}
}

// From reports the envelope and header sender — the address a reply
// derived here must never send to. See domain.SelfAddresser.
func (s *Sender) From() string { return s.cfg.From }

var (
	_ domain.Sender        = (*Sender)(nil)
	_ domain.SelfAddresser = (*Sender)(nil)
)
