package main

import (
	"context"
	"crypto/tls"
	"errors"
	"strings"
	"sync"
	"time"

	officeext "github.com/cto-up/office-ext-go"
	"github.com/emersion/go-imap/v2"
)

// Why an email was not sent. The page has the words.
const (
	reasonChanged     = "changed"
	reasonGone        = "gone"
	reasonLogin       = "login"
	reasonCertificate = "certificate"
	reasonRecipient   = "recipient"
	reasonTooLarge    = "too_large"
	reasonRefused     = "refused"
	reasonUnreachable = "unreachable"
	reasonDay         = "day"
)

const (
	// maxSends is how many emails leave at once.
	maxSends = 4
	// openTime is for all that comes before the email is given, and giveTime
	// for giving it: 25 MB on a slow line.
	openTime = 2 * time.Minute
	giveTime = 10 * time.Minute
	fileTime = 5 * time.Minute
	// The waits between two tries of an email that surely did not leave.
	firstRetry = 15 * time.Second
	lastRetry  = 4 * time.Minute
	// lastFiling is the longest wait between two tries at the copy in Sent.
	lastFiling = time.Hour
	// filingTries is how often a draft that left is looked for.
	filingTries = 5
	noteTime    = 10 * time.Second
	sweepEvery  = 30 * time.Second
)

// send notes that the person asked, once their draft is checked. It leaves
// after undoTime, whether Office is open or not.
func (x *service) send(ctx context.Context, c call) (string, error) {
	var in struct {
		Draft   string
		Version int
		Again   bool
	}
	if err := c.input(&in); err != nil {
		return "", err
	}
	if !draftRe.MatchString(in.Draft) {
		return "", problem("draft", "Save the draft first, then send it.", "Enregistrez d'abord le brouillon, puis envoyez-le.")
	}
	unlock, err := x.lock(ctx, c.box.key)
	if err != nil {
		return "", err
	}
	defer unlock()
	raw, k, release, err := x.theDraft(ctx, c.box, in.Draft)
	if err != nil {
		return "", err
	}
	defer release()
	if k.version != in.Version {
		return "", problem("version", "This draft was changed elsewhere since you opened it. Read it again before you send it.",
			"Ce brouillon a été modifié ailleurs depuis que vous l'avez ouvert. Relisez-le avant de l'envoyer.")
	}
	d := readDraft(raw)
	if err := d.sendable(); err != nil {
		return "", err
	}
	n, err := x.db.sentToday(ctx, c.box.key)
	if err != nil {
		return "", err
	}
	if n >= maxSentADay {
		return "", problem("", "You sent 200 emails today, the most for one day. Your draft is kept: send it tomorrow.",
			"Vous avez envoyé 200 emails aujourd'hui, le maximum pour un jour. Votre brouillon est gardé : envoyez-le demain.")
	}
	asked, err := x.db.ask(ctx, c.box.key, in.Draft, sealed(c.run.Connection.Settings, raw), in.Again, x.undo)
	if err != nil {
		return "", err
	}
	if !asked {
		row, _, err := x.db.sending(ctx, c.box.key, in.Draft)
		if err != nil {
			return "", err
		}
		if row.State == stateUnsure {
			return "", problem("again", "This email may have been sent already. Look in Sent or ask who should have it, then choose Send again or It was sent.",
				"Cet email est peut-être déjà parti. Regardez dans Envoyés ou demandez à qui devait le recevoir, puis choisissez Renvoyer ou Il est parti.")
		}
		return "", errDraftLeaving
	}
	x.sendSoon()
	return c.say("It leaves in 10 seconds.", "Il part dans 10 secondes."), c.run.SetData(map[string]any{"draft": in.Draft, "undoFor": x.undo.Milliseconds()})
}

func (d draft) sendable() error {
	switch {
	case len(d.everybody()) == 0:
		return problem("to", "Say who gets this email.", "Dites à qui envoyer cet email.")
	case strings.TrimSpace(d.Text) == "" && len(d.Files) == 0:
		return problem("text", "This email is empty. Write something, or attach a file.", "Cet email est vide. Écrivez quelque chose, ou joignez un fichier.")
	}
	return d.check()
}

func (x *service) cancelSend(ctx context.Context, c call) (string, error) {
	var in struct {
		Draft string
		Sent  bool
	}
	if err := c.input(&in); err != nil {
		return "", err
	}
	if in.Sent {
		ok, err := x.db.itWasSent(ctx, c.box.key, in.Draft)
		if err != nil {
			return "", err
		}
		if !ok {
			return "", problem("sent", "This is for an email that may have been sent. Read the list again.", "C'est pour un email qui est peut-être parti. Relisez la liste.")
		}
		x.sendSoon()
		return c.say("It goes to Sent. It is not sent again.", "Il va dans Envoyés. Il n'est pas renvoyé."), nil
	}
	ok, err := x.db.takeBack(ctx, c.box.key, in.Draft)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", problem("draft", "It is too late to undo: this email is leaving or has left. Read the list again.",
			"Il est trop tard pour annuler : cet email part ou est parti. Relisez la liste.")
	}
	return c.say("It was not sent. It is in your drafts.", "Il n'a pas été envoyé. Il est dans vos brouillons."), nil
}

// outcome is what became of one try.
type outcome struct {
	state, reason string
	recipient     int
}

func failed(reason string) outcome { return outcome{state: stateFailed, reason: reason} }

func (x *service) sendSoon() {
	select {
	case x.wake <- struct{}{}:
	default:
	}
}

// sendAll sends what is due, until ctx ends, and then lets what is given to a
// mail server come to its end.
func (x *service) sendAll(ctx context.Context, all *officeext.Installations) {
	var wg sync.WaitGroup
	defer wg.Wait()
	hands := make(chan struct{}, maxSends)
	for {
		wait, err := x.sendDue(ctx, all, hands, &wg)
		if err != nil && ctx.Err() == nil {
			x.log.Error("the emails to send were not looked at", "error", err)
			wait = noteTime
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		case <-x.wake:
		}
	}
}

func (x *service) sendDue(ctx context.Context, all *officeext.Installations, hands chan struct{}, wg *sync.WaitGroup) (time.Duration, error) {
	unsure, err := x.db.sweep(ctx)
	if err != nil {
		return 0, err
	}
	for _, k := range unsure {
		x.log.Warn("an email may have been sent: the service stopped while it gave it", "installation", k.installation)
		x.lookSoon(k)
	}
	for {
		select {
		case hands <- struct{}{}:
		case <-ctx.Done():
			return 0, nil
		}
		r, ok, err := x.db.claim(ctx)
		if !ok {
			<-hands
			if err != nil {
				return 0, err
			}
			return x.db.nextDue(ctx, sweepEvery)
		}
		wg.Go(func() {
			defer func() { <-hands; x.sendSoon() }()
			x.follow(ctx, all, r)
		})
	}
}

// follow does one step of one sending, and holds it while it does.
func (x *service) follow(ctx context.Context, all *officeext.Installations, r sending) {
	held, stop := context.WithCancel(context.WithoutCancel(ctx))
	defer stop()
	go func() {
		tick := time.NewTicker(leaseTime / 3)
		defer tick.Stop()
		for {
			select {
			case <-held.Done():
				return
			case <-tick.C:
				if err := x.db.renew(held, r); err != nil && held.Err() == nil {
					x.log.Error("a sending was not kept", "error", err)
				}
			}
		}
	}()
	in, conn, ok, err := x.whose(ctx, all, r.key)
	if err == nil && !ok {
		return // disconnected: the row is gone, or goes
	}
	var b box
	if err == nil {
		b, err = x.openBox(ctx, in, conn)
	}
	if err != nil {
		if ctx.Err() == nil {
			x.log.Error("a mailbox was not found again", "installation", r.installation, "error", err)
		}
		return // its lease ends, and it is taken again
	}
	if r.State == stateSent {
		err = x.fileCopy(ctx, b, r)
	} else {
		err = x.give(ctx, b, conn.Settings, r)
	}
	if err != nil && ctx.Err() == nil {
		x.log.Error("an email was not followed to its end", "installation", r.installation, "error", err)
	}
	x.tell(context.WithoutCancel(ctx), in, r.key)
}

func (x *service) whose(ctx context.Context, all *officeext.Installations, k key) (in officeext.Installation, c officeext.Connection, ok bool, err error) {
	list, err := all.List(ctx)
	if err != nil {
		return in, c, false, err
	}
	for _, in = range list {
		if in.ID != k.installation {
			continue
		}
		mine, err := all.Connections(ctx, in)
		if err != nil {
			return in, c, false, err
		}
		for _, c = range mine {
			if c.ID == k.connection {
				return in, c, true, nil
			}
		}
	}
	return in, officeext.Connection{}, false, nil
}

// give is one try, and notes what became of it whatever stops the service.
func (x *service) give(ctx context.Context, b box, settings []byte, r sending) error {
	open, cancel := context.WithTimeout(ctx, openTime)
	defer cancel()
	o, err := x.attempt(open, b, settings, r)
	if errors.Is(err, errTakenBack) {
		return nil
	}
	if err != nil {
		return err
	}
	wait := time.Duration(0)
	if o.state == stateWaiting {
		if wait = min(x.retry<<min(r.Attempts-1, 10), lastRetry); time.Since(r.Asked) > giveUpAfter {
			o = failed(o.reason)
		}
		if ctx.Err() != nil {
			wait = 0
		}
	}
	x.log.Info("an email", "installation", r.installation, "state", o.state, "reason", o.reason, "attempt", r.Attempts)
	note, end := context.WithTimeout(context.WithoutCancel(ctx), noteTime)
	defer end()
	_, err = x.db.ended(note, r, o, wait)
	return err
}

// attempt goes as far as the mail server lets it. Until handOver the person can
// take the email back; from then on nothing does.
func (x *service) attempt(ctx context.Context, b box, settings []byte, r sending) (outcome, error) {
	raw, _, release, err := x.theDraft(ctx, b, r.Draft)
	if err != nil {
		return notRead(err), nil
	}
	defer release()
	if sealed(settings, raw) != r.Approved {
		return failed(reasonChanged), nil
	}
	d := readDraft(raw)
	d.Files = nil
	write, size, err := leaving(raw, time.Now(), false)
	if err != nil {
		return failed(reasonGone), nil
	}
	out, err := x.openSMTP(ctx, b)
	if err != nil {
		return refusedBy(err), nil
	}
	defer out.close()
	if err := out.address(b.account.Address, d.everybody(), size); err != nil {
		return refusedBy(err), nil
	}
	if err := x.db.handOver(ctx, r); errors.Is(err, errDayFull) {
		return failed(reasonDay), nil
	} else if err != nil {
		return outcome{}, err
	}
	// From here the end of the service no longer cuts the conversation.
	out.keepOn()
	limit := time.AfterFunc(giveTime, func() { _ = out.conn.Close() })
	defer limit.Stop()
	switch err := out.give(write); {
	case errors.Is(err, errUnsure):
		return outcome{state: stateUnsure}, nil
	case err != nil:
		note, end := context.WithTimeout(context.WithoutCancel(ctx), noteTime)
		defer end()
		return refusedBy(err), x.db.uncount(note, r.key)
	}
	return outcome{state: stateSent}, nil
}

func notRead(err error) outcome {
	var f fault
	switch errors.As(err, &f); {
	case f == loginRefused, f == signInAgain:
		return failed(reasonLogin)
	case f == certificate:
		return failed(reasonCertificate)
	case f != "":
		return outcome{state: stateWaiting, reason: reasonUnreachable}
	}
	return failed(reasonGone)
}

func refusedBy(err error) outcome {
	o := failed(sendingReason(err))
	if o.reason == reasonUnreachable {
		o.state = stateWaiting
	}
	if no := (*refusal)(nil); errors.As(err, &no) {
		o.recipient = no.recipient
	}
	return o
}

// sendingReason is reasonUnreachable for what may pass if it is tried later.
func sendingReason(err error) string {
	var cert *tls.CertificateVerificationError
	var no *refusal
	switch {
	case errors.As(err, &cert), errors.Is(err, errNoTLS):
		return reasonCertificate
	case errors.Is(err, signInAgain):
		return reasonLogin
	case !errors.As(err, &no) || no.code < 500:
		return reasonUnreachable
	case no.step == stepLogin:
		return reasonLogin
	case no.step == stepRecipient:
		return reasonRecipient
	case no.step == stepSize || no.code == 552:
		return reasonTooLarge
	}
	return reasonRefused
}

// fileCopy puts the email in Sent and takes the draft away. It is done again
// until it works, each step only when it is not done yet.
func (x *service) fileCopy(ctx context.Context, b box, r sending) error {
	ctx, cancel := context.WithTimeout(ctx, fileTime)
	defer cancel()
	left := r.Asked
	if r.Ended != nil {
		left = *r.Ended
	}
	err := x.pool.with(ctx, b, func(s *session) error {
		k, ok, err := s.findDraft(r.Draft)
		if err != nil {
			return err
		}
		if !ok {
			// It was there when it left: a server may be late. A draft that stays
			// looks like an email that was not sent.
			if r.Attempts < filingTries {
				return gone
			}
			return nil
		}
		release, err := x.hold(ctx, k.size*3/2)
		if err != nil {
			return err
		}
		defer release()
		s.allow(k.size)
		raw, err := s.one(k.uid, &imap.FetchItemBodySection{}, k.size+1)
		if err != nil {
			return err
		}
		if !keepsCopies(b.IMAP) {
			if err := s.leaveCopy(b, r.Draft, raw, left); err != nil {
				return err
			}
			if err := s.at(k.place); err != nil {
				return err
			}
		}
		if err := s.remove(k.copies); err != nil {
			return err
		}
		head := headOf(raw)
		if p, ok := placeOf(strings.TrimSpace(head.Get(headAnswers))); ok && s.at(p) == nil {
			_ = s.flag(imap.UIDSetNum(p.uid), imap.StoreFlagsAdd, imap.FlagAnswered)
		}
		return nil
	})
	note, end := context.WithTimeout(context.WithoutCancel(ctx), noteTime)
	defer end()
	if err != nil {
		x.log.Warn("the copy of an email is not in Sent yet", "installation", r.installation, "reason", err)
	}
	return x.db.filed(note, r, err == nil, min(x.retry<<min(r.Attempts-1, 10), lastFiling))
}

func (s *session) leaveCopy(b box, id string, raw []byte, at time.Time) error {
	folder, err := s.needFolder(sent)
	if err != nil {
		return err
	}
	if _, err := s.open(folder); err != nil {
		return err
	}
	there, err := s.client.UIDSearch(&imap.SearchCriteria{Header: []imap.SearchCriteriaHeaderField{{Key: "Message-ID", Value: draft{ID: id}.messageID(b.account)}}}, nil).Wait()
	if err != nil {
		return err
	}
	if len(there.AllUIDs()) > 0 {
		return nil
	}
	write, size, err := leaving(raw, at, true)
	if err != nil {
		return err
	}
	_, err = s.append(folder, size, []imap.Flag{imap.FlagSeen}, at, write)
	return err
}
