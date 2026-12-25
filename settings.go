package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/mail"
	"regexp"
	"strings"
	"unicode/utf8"

	officeext "github.com/cto-up/office-ext-go"
)

const (
	maxAddress  = 254
	maxPassword = 200
	maxHost     = 200
	maxOwnName  = 100
)

// account is what a person fills in to connect (connect.schema.json).
type account struct {
	Address string `json:"address"`
	// Account is whom they signed in as at Microsoft or Google. With it, the
	// password and the servers typed are not used.
	Account  officeext.SignedIn `json:"account"`
	Password string             `json:"password"`
	Name     string             `json:"name"`
	IMAPHost string             `json:"imapHost"`
	SMTPHost string             `json:"smtpHost"`
}

func (a account) signedIn() bool { return a.Account.ID != "" }

func (a account) domain() string { return a.Address[strings.LastIndex(a.Address, "@")+1:] }

var hostRe = regexp.MustCompile(`^([A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?\.)+[A-Za-z]([A-Za-z0-9-]*[A-Za-z0-9])?$`)

func readAccount(raw json.RawMessage) (account, error) {
	var a account
	if json.Unmarshal(raw, &a) != nil {
		return a, errors.New("the account is not one of this extension")
	}
	a.Address, a.Name = strings.TrimSpace(a.Address), strings.TrimSpace(a.Name)
	a.IMAPHost, a.SMTPHost = strings.ToLower(strings.TrimSpace(a.IMAPHost)), strings.ToLower(strings.TrimSpace(a.SMTPHost))
	for _, f := range []struct {
		key, value string
		limit      int
	}{{"address", a.Address, maxAddress}, {"password", a.Password, maxPassword}, {"name", a.Name, maxOwnName}, {"imapHost", a.IMAPHost, maxHost}, {"smtpHost", a.SMTPHost, maxHost}} {
		if n := utf8.RuneCountInString(f.value); n > f.limit {
			return a, tooLong(f.key, n, f.limit)
		}
	}
	if m, err := mail.ParseAddress(a.Address); err != nil || m.Address != a.Address {
		return a, problem("address", "Type your email address, such as ben@example.com.", "Tapez votre adresse email, comme ben@example.com.")
	}
	if a.signedIn() && !strings.EqualFold(a.Account.Account, a.Address) {
		return a, problem("account",
			"You signed in as "+cut(a.Account.Account, 80)+", and your address here is "+cut(a.Address, 80)+". Sign in as that address, or change it.",
			"Vous vous êtes connecté avec "+cut(a.Account.Account, 80)+", et votre adresse ici est "+cut(a.Address, 80)+". Connectez-vous avec cette adresse, ou changez-la.")
	}
	if !a.signedIn() && a.Password == "" {
		return a, problem("password", "Sign in above, or type the password of this mailbox.", "Connectez-vous ci-dessus, ou tapez le mot de passe de cette boîte.")
	}
	for _, h := range []struct{ key, host string }{{"imapHost", a.IMAPHost}, {"smtpHost", a.SMTPHost}} {
		if h.host != "" && !hostRe.MatchString(h.host) {
			return a, problem(h.key, "Type the server's name only, such as mail.example.com.", "Tapez seulement le nom du serveur, comme mail.example.com.")
		}
	}
	return a, nil
}

func tooLong(field string, n, limit int) error {
	return problem(field,
		fmt.Sprintf("This is %d characters; the limit is %d. Shorten it: nothing was changed.", n, limit),
		fmt.Sprintf("Cela fait %d caractères ; la limite est de %d. Raccourcissez-le : rien n'a été changé.", n, limit))
}
