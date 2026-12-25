package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/smtp"
	"net/textproto"
	"strconv"
	"strings"
	"time"

	"github.com/cto-up/core-lib/pkg/shared/egress"
)

// As Shared inbox's smtp.go, for several recipients and for 25 MB.

const (
	// answerTime is how long the mail server has to take an email it was given
	// whole, and stepTime for each step before, or each 64 KB of the email.
	answerTime = 2 * time.Minute
	stepTime   = 45 * time.Second
	// reachTime is short: a port that is filtered never answers.
	reachTime = 5 * time.Second
	// maxSaid is what is read of a mail server in one conversation.
	maxSaid = 256 << 10
)

// submission are the ports a mailbox sends by: TLS from the first byte, else
// STARTTLS, which is then required.
var submission = [2]int{465, 587}

// refusal is the mail server's own no: nothing left.
type refusal struct {
	step string
	code int
	// recipient is which one was refused, from 1.
	recipient int
}

func (r *refusal) Error() string { return fmt.Sprintf("refused at %s: %d", r.step, r.code) }

// refusedAt keeps the code of what the server answered, never its words: they
// may repeat an address.
func refusedAt(step string, err error) error {
	var no *textproto.Error
	if errors.As(err, &no) {
		return &refusal{step: step, code: no.Code}
	}
	return err
}

// The steps of a conversation, for a refusal.
const (
	stepHello     = "hello"
	stepLogin     = "login"
	stepSize      = "size"
	stepSender    = "sender"
	stepRecipient = "recipient"
	stepText      = "text"
)

// outbound is a signed-in SMTP conversation. The end of its context closes it.
type outbound struct {
	step, answer time.Duration
	conn         net.Conn
	client       *smtp.Client
	stop         func() bool
}

// openSMTP signs in as the mailbox and sends nothing.
func (x *service) openSMTP(ctx context.Context, b box) (o *outbound, err error) {
	err = b.signingIn(ctx, func(err error) bool { return sendingReason(err) == reasonLogin }, func(way access) (err error) {
		o, err = x.openSMTPWith(ctx, b, way)
		return err
	})
	return o, err
}

func (x *service) openSMTPWith(ctx context.Context, b box, way access) (*outbound, error) {
	conn, direct, err := x.dialSMTP(ctx, b.SMTP)
	if err != nil {
		return nil, err
	}
	o := &outbound{conn: conn, step: x.step, answer: x.answer, stop: context.AfterFunc(ctx, func() { _ = conn.Close() })}
	_ = conn.SetDeadline(time.Now().Add(o.step))
	if err := o.signIn(ctx, b, way, direct); err != nil {
		o.close()
		return nil, err
	}
	return o, nil
}

func (x *service) dialSMTP(ctx context.Context, host string) (conn net.Conn, direct bool, err error) {
	d := egress.MailDialer()
	d.Timeout = reachTime
	for i, port := range x.smtpPorts {
		conn, err = d.DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
		if err == nil {
			m := &measured{Conn: conn}
			m.left.Store(maxSaid)
			return m, i == 0, nil
		}
	}
	return nil, false, err
}

func (o *outbound) signIn(ctx context.Context, b box, way access, direct bool) error {
	secure := &tls.Config{ServerName: b.SMTP, MinVersion: tls.VersionTLS12}
	conn := o.conn
	if direct {
		t := tls.Client(o.conn, secure)
		if err := t.HandshakeContext(ctx); err != nil {
			return err
		}
		conn = t
	}
	c, err := smtp.NewClient(conn, b.SMTP)
	if err != nil {
		return refusedAt(stepHello, err)
	}
	o.client = c
	if err := c.Hello(b.account.domain()); err != nil {
		return refusedAt(stepHello, err)
	}
	if !direct {
		if ok, _ := c.Extension("STARTTLS"); !ok {
			return errNoTLS
		}
		if err := c.StartTLS(secure); err != nil {
			return refusedAt(stepHello, err)
		}
	}
	if ok, _ := c.Extension("AUTH"); !ok {
		return &refusal{step: stepLogin, code: 504}
	}
	return refusedAt(stepLogin, c.Auth(way.smtp(c, b.SMTP)))
}

// address says who writes and to whom. One refused recipient refuses the email:
// it leaves to everybody or to nobody.
func (o *outbound) address(from string, to []string, size int64) error {
	if ok, most := o.client.Extension("SIZE"); ok {
		if n, err := strconv.ParseInt(strings.TrimSpace(most), 10, 64); err == nil && n > 0 && size > n {
			return &refusal{step: stepSize, code: 552}
		}
	}
	_ = o.conn.SetDeadline(time.Now().Add(o.step))
	if err := o.client.Mail(from); err != nil {
		return refusedAt(stepSender, err)
	}
	for i, one := range to {
		_ = o.conn.SetDeadline(time.Now().Add(o.step))
		err := refusedAt(stepRecipient, o.client.Rcpt(one))
		if no := (*refusal)(nil); errors.As(err, &no) {
			no.recipient = i + 1
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// errUnsure: the email was given whole and nothing was answered. Nobody knows
// whether it left.
var errUnsure = errors.New("the mail server did not say whether it took the email")

// give hands the email over. Its error is errUnsure from the moment the server
// may have it whole, unless it says no.
func (o *outbound) give(write func(io.Writer) error) error {
	_ = o.conn.SetDeadline(time.Now().Add(o.step))
	w, err := o.client.Data()
	if err != nil {
		return refusedAt(stepText, err)
	}
	// Without its last line, which Close writes, a server drops the email.
	if err := write(&paced{w, o.conn, o.step}); err != nil {
		// QUIT would write that line first.
		_ = o.conn.Close()
		return refusedAt(stepText, err)
	}
	_ = o.conn.SetDeadline(time.Now().Add(o.answer))
	if err := w.Close(); err != nil {
		if no := (*refusal)(nil); errors.As(refusedAt(stepText, err), &no) {
			return no
		}
		return errUnsure
	}
	return nil
}

// paced gives each piece of a long email its own time.
type paced struct {
	w    io.Writer
	conn net.Conn
	step time.Duration
}

func (p *paced) Write(b []byte) (n int, err error) {
	for len(b) > 0 && err == nil {
		_ = p.conn.SetDeadline(time.Now().Add(p.step))
		piece := b[:min(len(b), 64<<10)]
		var done int
		done, err = p.w.Write(piece)
		n, b = n+done, b[len(piece):]
	}
	return n, err
}

// keepOn has the end of the context no longer cut the conversation: the email
// is about to be given.
func (o *outbound) keepOn() bool { return o.stop() }

func (o *outbound) close() {
	o.stop()
	if o.client != nil {
		_ = o.conn.SetDeadline(time.Now().Add(reachTime))
		_ = o.client.Quit()
	}
	_ = o.conn.Close()
}
