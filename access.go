package main

import (
	"context"
	"errors"
	"net/smtp"
	"strings"

	officeext "github.com/cto-up/office-ext-go"
	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

// access is one way in to a mailbox, for one connection.
type access interface {
	// imap signs in on a new connection. An *imap.Error is a refusal.
	imap(c *imapclient.Client) error
	// smtp is how to sign in to the server that sends.
	smtp(c *smtp.Client, host string) smtp.Auth
}

// signingIn gives do the way in to b. With a token that the server refuses, it
// does it once more with a new one: an access taken back is then known at once.
func (b box) signingIn(ctx context.Context, refused func(error) bool, do func(access) error) error {
	a := b.account
	if !a.signedIn() {
		return do(withPassword{a.Address, a.Password})
	}
	// A token opens a whole mailbox: its provider's own servers alone get it.
	if own := signInServers[a.Account.Provider]; own.IMAP == "" || own != b.servers {
		return errOtherServers
	}
	token, err := b.in.Token(ctx, a.Account)
	if err != nil {
		return noToken(ctx, err)
	}
	if err = do(withToken{a.Address, token}); err == nil || !refused(err) {
		return err
	}
	if token, err = b.in.RenewToken(ctx, a.Account, token); err != nil {
		return noToken(ctx, err)
	}
	return do(withToken{a.Address, token})
}

var errOtherServers = errors.New("a token is for the servers of its provider only")

// noToken keeps nothing of what a provider said.
func noToken(ctx context.Context, err error) error {
	if errors.Is(err, officeext.ErrSignInAgain) {
		return signInAgain
	}
	return faultOf(ctx, err)
}

// withToken is XOAUTH2, of Microsoft 365 and Google.
type withToken struct{ user, token string }

func (t withToken) first() []byte {
	return []byte("user=" + t.user + "\x01auth=Bearer " + t.token + "\x01\x01")
}

func (t withToken) imap(c *imapclient.Client) error { return c.Authenticate(imapToken{t}) }

func (t withToken) smtp(*smtp.Client, string) smtp.Auth { return smtpToken{t} }

type imapToken struct{ withToken }

func (t imapToken) Start() (string, []byte, error) { return "XOAUTH2", t.first(), nil }

// Next is asked only when the server says why it refuses.
func (imapToken) Next([]byte) ([]byte, error) {
	return nil, &imap.Error{Type: imap.StatusResponseTypeNo, Text: "the token was refused"}
}

type smtpToken struct{ withToken }

func (t smtpToken) Start(server *smtp.ServerInfo) (string, []byte, error) {
	if !server.TLS {
		return "", nil, errNoTLS
	}
	return "XOAUTH2", t.first(), nil
}

// Next answers the reason of a refusal with an empty line: only then does the
// server say no.
func (smtpToken) Next(_ []byte, more bool) ([]byte, error) {
	if !more {
		return nil, nil
	}
	return []byte{}, nil
}

type withPassword struct{ user, password string }

func (p withPassword) imap(c *imapclient.Client) error {
	return c.Login(p.user, p.password).Wait()
}

// smtp prefers PLAIN: some servers offer LOGIN alone.
func (p withPassword) smtp(c *smtp.Client, host string) smtp.Auth {
	if _, offered := c.Extension("AUTH"); !strings.Contains(offered, "PLAIN") && strings.Contains(offered, "LOGIN") {
		return &loginAuth{answers: []string{p.user, p.password}}
	}
	return smtp.PlainAuth("", p.user, p.password, host)
}

type loginAuth struct{ answers []string }

func (a *loginAuth) Start(server *smtp.ServerInfo) (string, []byte, error) {
	if !server.TLS {
		return "", nil, errNoTLS
	}
	return "LOGIN", nil, nil
}

func (a *loginAuth) Next(_ []byte, more bool) ([]byte, error) {
	if !more {
		return nil, nil
	}
	if len(a.answers) == 0 {
		return nil, errors.New("the server asks for more than an address and a password")
	}
	answer := a.answers[0]
	a.answers = a.answers[1:]
	return []byte(answer), nil
}
