package main

import (
	"encoding/json"
	"strings"
	"testing"

	officeext "github.com/cto-up/office-ext-go"
	"github.com/cto-up/office-ext-go/officeexttest"
)

type signInRig struct {
	*rig
	provider *officeexttest.Provider
}

func newSignInRig(t *testing.T, key string) signInRig {
	t.Helper()
	p := officeexttest.NewProvider(t, key, benAddress)
	r := signInRig{newRig(t, officeexttest.WithProviders(p.Config(signInScopes[key]...))), p}
	r.mail.set(func() { r.mail.holder = p.AccountOf })
	r.smtp.set(func() { r.smtp.holder = p.AccountOf })
	return r
}

func signedIn(account any) map[string]any {
	return map[string]any{"address": benAddress, "account": account}
}

func TestSigningInReadsAndSends_Integration(t *testing.T) {
	for key, at := range map[string]servers{"microsoft": {microsoft, "smtp.office365.com"}, "google": {gmail, "smtp.gmail.com"}} {
		t.Run(key, func(t *testing.T) {
			r := newSignInRig(t, key)
			// What was typed is not used: a token goes to its provider alone.
			s := signedIn(r.in.SignIn("account", key, benAddress))
			s["imapHost"], s["smtpHost"], s["password"] = mailHost, smtpName, "other"
			r.in.Connect(ben, s)
			if n := r.number(`SELECT count(*)::int FROM {prefix}_mailboxes WHERE imap = $1 AND smtp = $2`, at.IMAP, at.SMTP); n != 1 {
				t.Errorf("not read and sent by %v", at)
			}
			r.mail.put(benAddress, "INBOX", letter{ID: "msg-1"}.String())
			r.first(ben, inbox)
			d := r.written()
			r.work()
			r.send(d)
			r.filed()
			if len(r.smtp.sent()) != 1 || len(r.raws("Drafts")) != 0 {
				t.Errorf("it left %d times", len(r.smtp.sent()))
			}
			for _, secret := range []string{"access-", "refresh-"} {
				if strings.Contains(r.logs.String(), secret) {
					t.Errorf("a token is in the logs")
				}
			}
		})
	}
}

func TestATokenGoesToItsProviderAlone_Integration(t *testing.T) {
	r := newSignInRig(t, "google")
	r.in.Connect(ben, signedIn(r.in.SignIn("account", "google", benAddress)))
	r.x.pool.closeAll()
	r.mail.set(func() { r.mail.logins = 0 })
	r.sql(`UPDATE {prefix}_mailboxes SET imap = $1, smtp = $2`, mailHost, smtpName)
	asked := 0
	count := func(string) string { asked++; return "" }
	r.mail.set(func() { r.mail.holder = count })
	r.smtp.set(func() { r.smtp.holder = count })
	if run := r.run(ben, "list", nil); run.Status() != officeexttest.Failed || asked != 0 {
		t.Errorf("%s, the token was shown %d times", run.Status(), asked)
	}
	b, err := r.x.boxOfTest(r.rig)
	must(t, err)
	if o, err := r.x.openSMTP(t.Context(), b); err == nil || asked != 0 {
		o.close()
		t.Errorf("the token was shown %d times to the server that sends", asked)
	}
}

func TestSigningInAsAnotherAddressIsRefused_Integration(t *testing.T) {
	r := newSignInRig(t, "microsoft")
	r.provider.SignsInAs(anaAddress)
	account, problem := r.in.TrySignIn("account", "microsoft", benAddress)
	if problem == nil {
		connected, a := r.in.TryConnect(ben, signedIn(account))
		if connected != nil {
			t.Fatal("another address was taken")
		}
		problem = a.Problem
	}
	if m := problem.Message["en"]; problem.Field != "account" || !strings.Contains(m, anaAddress) || !strings.Contains(m, benAddress) {
		t.Errorf("it says %+v", problem)
	}
}

func TestAnAccessTakenBackKeepsTheDraft_Integration(t *testing.T) {
	r := newSignInRig(t, "microsoft")
	account := r.in.Connect(ben, signedIn(r.in.SignIn("account", "microsoft", benAddress)))
	d := r.written()
	r.provider.Revoke()
	r.x.pool.closeAll()
	r.refuses(ben, "list", nil, "Sign in again")
	if again := account.SignInState().Again; len(again) != 1 || again[0] != "account" {
		t.Errorf("to sign in again: %v", again)
	}

	account.Disconnect()
	r.in.Connect(ben, signedIn(r.in.SignIn("account", "microsoft", benAddress)))
	// Taken back between Send and the sending.
	r.send(d)
	r.provider.Revoke()
	r.x.pool.closeAll()
	r.work()
	until(t, "it is not sent, and says why", func() bool {
		return r.number(`SELECT count(*) FROM {prefix}_sends WHERE state = 'failed' AND reason = 'login'`) == 1
	})
	if len(r.smtp.sent()) != 0 {
		t.Error("it left")
	}
}

func TestATokenThatIsRefusedIsRenewedOnce_Integration(t *testing.T) {
	r := newSignInRig(t, "microsoft")
	r.in.Connect(ben, signedIn(r.in.SignIn("account", "microsoft", benAddress)))
	once := func() func(string) string {
		refuse := true
		return func(token string) string {
			if refuse {
				refuse = false
				return ""
			}
			return r.provider.AccountOf(token)
		}
	}
	d := r.written()
	r.x.pool.closeAll()
	before := r.provider.Renewals()
	r.mail.set(func() { r.mail.holder = once() })
	r.listOf(ben, inbox)
	r.smtp.set(func() { r.smtp.holder = once() })
	r.work()
	r.send(d)
	r.filed()
	if n := r.provider.Renewals() - before; n != 2 || len(r.smtp.sent()) != 1 {
		t.Errorf("renewed %d times, left %d times", n, len(r.smtp.sent()))
	}
	r.mail.set(func() { r.mail.holder = func(string) string { return "" } })
	r.provider.SignsInAs(benAddress)
	if a := r.in.CheckConnection(signedIn(r.in.SignIn("account", "microsoft", benAddress))); a.OK || a.Problem.Field != "account" || !strings.Contains(a.Problem.Message["en"], "allow IMAP") {
		t.Errorf("a mailbox without IMAP: %+v", a)
	}
}

func TestWhichWayToSignIn(t *testing.T) {
	ref := officeext.SignedIn{ID: "0b5a2f7e-6d0f-4a51-9d7e-0f4f1f8f3a11", Provider: "microsoft", Account: "BEN@acme.TEST"}
	other, unknown := ref, ref
	other.Account, unknown.Provider = strings.Repeat("x", 300)+"@acme.test", "other"
	for name, c := range map[string]struct {
		account  officeext.SignedIn
		password string
		field    string
		at       servers
	}{
		"a password":                  {password: password, at: servers{mailHost, smtpName}},
		"a sign-in, its case ignored": {account: ref, at: signInServers["microsoft"]},
		"both, the sign-in is used":   {account: ref, password: password, at: signInServers["microsoft"]},
		"neither":                     {field: "password"},
		"another address":             {account: other, field: "account"},
		"a provider nobody knows":     {account: unknown},
	} {
		raw, _ := json.Marshal(map[string]any{"address": benAddress, "account": c.account, "password": c.password, "imapHost": mailHost, "smtpHost": smtpName})
		a, err := readAccount(raw)
		if c.field != "" {
			if p, _ := err.(officeext.Problem); p.Field != c.field || len([]rune(p.Message["en"])) > 300 || len([]rune(p.Message["fr"])) > 300 {
				t.Errorf("%s: %v", name, err)
			}
			continue
		}
		must(t, err)
		if at, err := newService(nil, nil).find(t.Context(), a); at != c.at || (err == nil) != (at.IMAP != "") {
			t.Errorf("%s: %+v, %v", name, at, err)
		}
	}
	if at := signInServers["google"]; at != (servers{gmail, "smtp.gmail.com"}) {
		t.Errorf("Google is at %+v", at)
	}
}
