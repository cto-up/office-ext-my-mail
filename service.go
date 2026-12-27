package main

import (
	"context"
	"encoding/json"
	"errors"
	"hash/fnv"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/sync/semaphore"

	officeext "github.com/cto-up/office-ext-go"
)

const (
	// checkTime leaves the service the time to say what is wrong before the kit
	// gives up on the call.
	checkTime = 15 * time.Second
	// The time of a command: with a file in it, or not.
	shortTime = 40 * time.Second
	longTime  = 5 * time.Minute
	// memory is what the contents of emails take of the container's 256 MB, in
	// all. What is over waits.
	memory = 75 << 20
)

// service is the extension.
type service struct {
	db           *store
	log          *slog.Logger
	names        names
	web          *http.Client
	imapPort     int
	smtpPorts    [2]int
	pool         *pool
	memory       *semaphore.Weighted
	undo         time.Duration
	step, answer time.Duration
	retry        time.Duration
	every        time.Duration
	wake         chan struct{}
	// locks have one change of drafts at a time in a mailbox, by its hash.
	locks [64]chan struct{}

	mu      sync.Mutex
	watched map[key]*watched
}

func newService(db *store, log *slog.Logger) *service {
	x := &service{
		db: db, log: log, names: net.DefaultResolver, web: publicWeb(), imapPort: imapPort, smtpPorts: submission,
		memory: semaphore.NewWeighted(memory), undo: undoTime, step: stepTime, answer: answerTime, retry: firstRetry, every: watchEvery, wake: make(chan struct{}, 1), watched: map[key]*watched{},
	}
	x.pool = newPool(x.dial)
	for i := range x.locks {
		x.locks[i] = make(chan struct{}, 1)
	}
	return x
}

// Check, Configure and Erase are of the organization, which has nothing to set.
func (x *service) Check(context.Context, officeext.Installation, json.RawMessage) (officeext.CheckResult, error) {
	return officeext.CheckResult{}, nil
}

func (x *service) Configure(context.Context, officeext.Installation, json.RawMessage) error {
	return nil
}

// Erase has nothing left to do: each account was disconnected before, and the
// tables go with the installation.
func (x *service) Erase(context.Context, officeext.Installation) error { return nil }

func (x *service) CheckConnection(ctx context.Context, in officeext.Installation, settings json.RawMessage) (officeext.CheckResult, error) {
	_, err := x.try(ctx, in, settings)
	return officeext.CheckResult{}, err
}

func (x *service) Connect(ctx context.Context, in officeext.Installation, c officeext.Connection) error {
	at, err := x.try(ctx, in, c.Settings)
	if err != nil {
		return err
	}
	k := key{in.ID, c.ID}
	x.pool.forget(k)
	return x.db.connect(ctx, k, at)
}

func (x *service) Disconnect(ctx context.Context, in officeext.Installation, connection string) error {
	k := key{in.ID, connection}
	x.pool.forget(k)
	x.mu.Lock()
	delete(x.watched, k)
	x.mu.Unlock()
	return x.db.disconnect(ctx, k)
}

// try opens the mailbox, and signs in where emails leave from without sending
// anything.
func (x *service) try(ctx context.Context, in officeext.Installation, settings json.RawMessage) (servers, error) {
	ctx, cancel := context.WithTimeout(ctx, checkTime)
	defer cancel()
	a, err := readAccount(settings)
	if err != nil {
		return servers{}, err
	}
	at, err := x.find(ctx, a)
	if err != nil {
		return at, err
	}
	b := box{servers: at, in: in, account: a}
	s, err := x.dial(ctx, b)
	if err != nil {
		return at, explain(err, at, a.signedIn())
	}
	s.close()
	o, err := x.openSMTP(ctx, b)
	if err != nil {
		return at, explainSending(sendingReason(err), at, a.signedIn())
	}
	o.close()
	return at, nil
}

func explain(err error, at servers, signedIn bool) error {
	host := cut(at.IMAP, 80)
	switch {
	case errors.Is(err, signInAgain):
		return problem("account",
			"The access to this mailbox ended at its provider. Sign in again.",
			"L'accès à cette boîte a pris fin chez son fournisseur. Connectez-vous à nouveau.")
	case errors.Is(err, loginRefused) && signedIn:
		return problem("account",
			host+" refused this mailbox, though you signed in. An administrator of your organization's mail has to allow IMAP for it.",
			host+" a refusé cette boîte, alors que vous vous êtes connecté. Un administrateur de la messagerie de votre organisation doit autoriser IMAP pour elle.")
	case errors.Is(err, loginRefused):
		p := providerAt(at.IMAP)
		if p.help == "" {
			return problem("password",
				host+" refused this address and this password. Type the password of the mailbox itself; if you sign in with a code too, make a password for an application at your provider.",
				host+" a refusé cette adresse et ce mot de passe. Tapez celui de la boîte elle-même ; si vous vous connectez aussi avec un code, créez un mot de passe d'application chez votre fournisseur.")
		}
		return problem("password",
			p.name+" refused this address and this password. Type the password of the mailbox itself, or a password made for an application: "+p.help,
			p.name+" a refusé cette adresse et ce mot de passe. Tapez celui de la boîte elle-même, ou un mot de passe d'application : "+p.help)
	case errors.Is(err, certificate):
		return problem("imapHost",
			host+" did not prove that it is this server. Check its name with your provider.",
			host+" n'a pas prouvé qu'il est bien ce serveur. Vérifiez son nom chez votre fournisseur.")
	}
	return problem("imapHost",
		host+" does not answer as a mail server (IMAP, port 993). Check its name, or try again in a few minutes.",
		host+" ne répond pas comme un serveur de messagerie (IMAP, port 993). Vérifiez son nom, ou réessayez dans quelques minutes.")
}

func explainSending(reason string, at servers, signedIn bool) error {
	host := cut(at.SMTP, 80)
	switch {
	case reason == reasonLogin && signedIn:
		return problem("account",
			host+" refused to send, though the mailbox opens. An administrator of your organization's mail has to allow it: at Microsoft, it is Authenticated SMTP, for this mailbox.",
			host+" a refusé d'envoyer, alors que la boîte s'ouvre. Un administrateur de la messagerie de votre organisation doit l'autoriser : chez Microsoft, c'est SMTP authentifié, pour cette boîte.")
	case reason == reasonLogin:
		return problem("password",
			host+" refused this address and this password for sending, though they open the mailbox. Your provider may ask to allow it, or for another server.",
			host+" a refusé cette adresse et ce mot de passe pour l'envoi, alors qu'ils ouvrent la boîte. Votre fournisseur demande peut-être de l'autoriser, ou un autre serveur.")
	case reason == reasonCertificate:
		return problem("smtpHost",
			host+" did not prove that it is this server, or offers no protected connection. Check its name with your provider.",
			host+" n'a pas prouvé qu'il est bien ce serveur, ou n'offre pas de connexion protégée. Vérifiez son nom chez votre fournisseur.")
	}
	return problem("smtpHost",
		host+" does not answer as a server that sends emails (SMTP, port 465 or 587). Check its name, or try again in a few minutes.",
		host+" ne répond pas comme un serveur d'envoi (SMTP, port 465 ou 587). Vérifiez son nom, ou réessayez dans quelques minutes.")
}

// call is one command of somebody, on their own mailbox.
type call struct {
	in  officeext.Installation
	run officeext.Run
	box box
}

func (c call) agent() bool { return c.run.By.Kind != officeext.WriterPerson }

func (c call) say(en, fr string) string { return officeext.Text{"en": en, "fr": fr}.In(c.run.Locale) }

func (c call) input(into any) error {
	if len(c.run.Input) == 0 {
		return nil
	}
	if json.Unmarshal(c.run.Input, into) != nil {
		return problem("", "What was sent is not what this command takes. Nothing was changed.", "Ce qui a été envoyé n'est pas ce que cette commande attend. Rien n'a été changé.")
	}
	return nil
}

type does func(ctx context.Context, c call) (string, error)

func (x *service) Commands() map[string]officeext.Command {
	const people, everybody = true, false
	return map[string]officeext.Command{
		"ctoup_mymail_list":        x.command(everybody, shortTime, x.list),
		"ctoup_mymail_open":        x.command(everybody, shortTime, x.open),
		"ctoup_mymail_search":      x.command(everybody, searchTime, x.search),
		"ctoup_mymail_describe":    x.command(everybody, thingTime, x.things(x.describeThings)),
		"ctoup_mymail_find":        x.command(everybody, thingTime, x.things(x.findThings)),
		"ctoup_mymail_save_draft":  x.command(everybody, longTime, x.saveDraft),
		"ctoup_mymail_move":        x.command(everybody, shortTime, x.move),
		"ctoup_mymail_send":        x.command(people, longTime, x.send),
		"ctoup_mymail_cancel_send": x.command(people, shortTime, x.cancelSend),
		"ctoup_mymail_unsubscribe": x.command(people, longTime, x.unsubscribe),
		"ctoup_mymail_attach":      x.command(people, longTime, x.attach),
		"ctoup_mymail_file":        x.command(people, longTime, x.file),
	}
}

func (x *service) command(peopleOnly bool, limit time.Duration, do does) officeext.Command {
	return func(ctx context.Context, in officeext.Installation, run officeext.Run) (string, error) {
		if peopleOnly && run.By.Kind != officeext.WriterPerson {
			return "", problem("", "Only the person whose mailbox it is can do this. Tell them what is ready, and stop.",
				"Seule la personne à qui est la boîte peut le faire. Dites-lui ce qui est prêt, et arrêtez-vous.")
		}
		c := call{in: in, run: run}
		var err error
		if c.box, err = x.boxOf(ctx, in, run); err != nil {
			return "", err
		}
		ctx, cancel := context.WithTimeout(ctx, limit)
		defer cancel()
		sentence, err := do(ctx, c)
		if err != nil {
			return "", said(err)
		}
		return sentence, nil
	}
}

var errNotTheirs = officeext.Problem{Message: officeext.Text{
	"en": "This mailbox is not connected for you. Open My mail to connect yours.",
	"fr": "Cette boîte n'est pas connectée pour vous. Ouvrez Mes mails pour connecter la vôtre.",
}}

// boxOf is the mailbox of the connection a run came with, and of no other. That
// the connection is theirs, Office says; who first used it, we remember.
func (x *service) boxOf(ctx context.Context, in officeext.Installation, run officeext.Run) (box, error) {
	if run.Connection.ID == "" || len(run.Connection.Settings) == 0 {
		return box{}, errNotTheirs
	}
	b, err := x.openBox(ctx, in, run.Connection)
	if errors.Is(err, pgx.ErrNoRows) {
		return b, errNotTheirs
	}
	if err != nil || run.By.Kind != officeext.WriterPerson {
		return b, err
	}
	theirs, err := x.db.owned(ctx, b.key, sealed(run.Connection.Settings, []byte("owner "+run.By.ID)))
	if err == nil && !theirs {
		return box{}, errNotTheirs
	}
	return b, err
}

func (x *service) openBox(ctx context.Context, in officeext.Installation, c officeext.Connection) (box, error) {
	b := box{key: key{in.ID, c.ID}, in: in}
	var err error
	if b.account, err = readAccount(c.Settings); err != nil {
		return b, err
	}
	b.servers, err = x.db.servers(ctx, b.key)
	return b, err
}

// lock has one change of the drafts of a mailbox at a time.
func (x *service) lock(ctx context.Context, k key) (unlock func(), err error) {
	h := fnv.New32a()
	_, _ = h.Write([]byte(k.installation + k.connection))
	l := x.locks[h.Sum32()%uint32(len(x.locks))]
	select {
	case l <- struct{}{}:
		return func() { <-l }, nil
	case <-ctx.Done():
		return nil, busy
	}
}

// hold keeps n bytes of memory for contents. It is asked with a connection in
// hand, and who has memory never waits for a connection: no two wait for each
// other.
func (x *service) hold(ctx context.Context, n int64) (release func(), err error) {
	n = min(max(n, 1<<20), memory)
	if x.memory.Acquire(ctx, n) != nil {
		return nil, busy
	}
	return sync.OnceFunc(func() { x.memory.Release(n) }), nil
}
