package main

import (
	"context"
	"crypto/tls"
	"errors"
	"slices"

	officeext "github.com/cto-up/office-ext-go"
	"github.com/emersion/go-imap/v2"
)

// fault is why something with a mail server went wrong, in our words. Errors
// are logged, and what a server answers may repeat an address, a subject or
// what was looked for: only a fault leaves the code that spoke to it.
type fault string

func (f fault) Error() string { return string(f) }

const (
	loginRefused fault = "login refused"
	signInAgain  fault = "sign in again"
	certificate  fault = "certificate refused"
	unreachable  fault = "unreachable"
	tooSlow      fault = "too slow"
	noFolder     fault = "no such folder"
	refused      fault = "refused by the mail server"
	gone         fault = "the email is not there"
	busy         fault = "too many at once"
)

var errNoTLS = errors.New("the server does not offer a protected connection")

// faultOf keeps nothing of err but its kind.
func faultOf(ctx context.Context, err error) error {
	var f fault
	var cert *tls.CertificateVerificationError
	var no *imap.Error
	var problem officeext.Problem
	switch {
	case err == nil:
		return nil
	case errors.As(err, &f), errors.As(err, &problem):
		return err
	case ctx.Err() != nil:
		return tooSlow
	case errors.As(err, &cert), errors.Is(err, errNoTLS):
		return certificate
	case errors.As(err, &no):
		if slices.Contains([]imap.ResponseCode{imap.ResponseCodeNonExistent, imap.ResponseCodeTryCreate}, no.Code) {
			return noFolder
		}
		return refused
	}
	return unreachable
}

func problem(field, en, fr string) officeext.Problem {
	return officeext.Problem{Field: field, Message: officeext.Text{"en": en, "fr": fr}}
}

// said is what a person reads of a fault in a command. It says the same of a
// server that does not answer and of one inside our own network, so that
// nobody can map it from here.
func said(err error) error {
	var f fault
	if !errors.As(err, &f) {
		return err
	}
	switch f {
	case loginRefused:
		return problem("", "Your mailbox no longer lets you in: your password may have changed. Disconnect My mail, then connect it again.",
			"Votre boîte ne vous laisse plus entrer : votre mot de passe a peut-être changé. Déconnectez Mes mails, puis reconnectez-le.")
	case signInAgain:
		return problem("", "The access to your mailbox ended at your provider. Sign in again in your account of My mail.",
			"L'accès à votre boîte a pris fin chez votre fournisseur. Reconnectez-vous dans votre compte de Mes mails.")
	case certificate:
		return problem("", "Your mail server did not prove who it is, so nothing was asked of it. Try again later, or ask your provider.",
			"Votre serveur de messagerie n'a pas prouvé son identité, donc rien ne lui a été demandé. Réessayez plus tard, ou demandez à votre fournisseur.")
	case tooSlow, busy:
		return problem("", "Your mail server takes too long. Try again in a minute.", "Votre serveur de messagerie met trop de temps. Réessayez dans une minute.")
	case noFolder:
		return problem("", "Your mailbox does not have this folder.", "Votre boîte n'a pas ce dossier.")
	case refused:
		return problem("", "Your mail server refused this. Try again, or do it in your usual mail program.", "Votre serveur de messagerie a refusé. Réessayez, ou faites-le dans votre messagerie habituelle.")
	case gone:
		return problem("", "This email is no longer there: it was moved or deleted. Read the list again.", "Cet email n'est plus là : il a été déplacé ou supprimé. Relisez la liste.")
	}
	return problem("", "Your mail server does not answer. Try again in a few minutes.", "Votre serveur de messagerie ne répond pas. Réessayez dans quelques minutes.")
}
