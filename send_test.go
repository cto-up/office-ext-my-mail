package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/quotedprintable"
	"net/mail"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"

	"github.com/cto-up/office-ext-go/officeexttest"
)

var vera = officeexttest.Agent("ben")

func (r *rig) save(by officeexttest.Writer, in inputs) saved {
	r.t.Helper()
	var s saved
	r.ask(by, "save_draft", in, &s)
	return s
}

// raws are the emails of a folder of Ben's, as the server has them.
func (r *rig) raws(folder string) []string {
	r.t.Helper()
	u := r.mail.boxes[benAddress]
	at, err := u.Status(folder, &imap.StatusOptions{NumMessages: true})
	if err != nil {
		return nil
	}
	b, err := r.x.boxOfTest(r)
	must(r.t, err)
	var out []string
	must(r.t, r.x.pool.with(r.t.Context(), b, func(s *session) error {
		out = nil
		if *at.NumMessages == 0 {
			return nil
		}
		if _, err := s.open(folder); err != nil {
			return err
		}
		var all imap.SeqSet
		all.AddRange(1, *at.NumMessages)
		s.allow(100 << 20)
		found, err := s.fetch(all, &imap.FetchOptions{BodySection: []*imap.FetchItemBodySection{{Peek: true}}}, 100<<20)
		for _, f := range found {
			out = append(out, string(f.data[0]))
		}
		return err
	}))
	return out
}

func (x *service) boxOfTest(r *rig) (box, error) {
	list, err := r.all.List(r.t.Context())
	must(r.t, err)
	mine, err := r.all.Connections(r.t.Context(), list[0])
	must(r.t, err)
	for _, c := range mine {
		if c.Setting("address") == benAddress {
			return x.openBox(r.t.Context(), list[0], c)
		}
	}
	return box{}, io.EOF
}

func (r *rig) states() string {
	r.t.Helper()
	var all []string
	for _, s := range r.listOf(ben, drafts).Sendings {
		all = append(all, strings.TrimSuffix(s.State+" "+s.Reason, " "))
	}
	return strings.Join(all, ",")
}

func (r *rig) becomes(state string) {
	r.t.Helper()
	last := ""
	until(r.t, "a sending is "+state, func() bool { last = r.states(); return last == state })
}

func (r *rig) filed() {
	r.t.Helper()
	until(r.t, "the copy is in Sent", func() bool { return r.number(`SELECT count(*) FROM {prefix}_sends WHERE state = 'sent' AND filed`) > 0 })
}

func bodyText(t testing.TB, raw string) (*mail.Message, string) {
	t.Helper()
	m, err := mail.ReadMessage(strings.NewReader(raw))
	must(t, err)
	b, err := io.ReadAll(quotedprintable.NewReader(m.Body))
	must(t, err)
	return m, strings.ReplaceAll(string(b), "\r\n", "\n")
}

func TestADraftLivesInTheMailbox_Integration(t *testing.T) {
	r := connected(t)
	r.mail.put(benAddress, "INBOX", letter{ID: "msg-1", Subject: "Invoice", Cc: "zoe@client.example", Text: "It is\r\nwrong"}.String())
	id := r.first(ben, inbox)
	one := r.save(ben, inputs{"answers": id, "text": "Hello Léa,\n"})
	if one.Version != 1 || one.Subject != "Re: Invoice" || len(one.Quoted.To) != 1 || one.Quoted.To[0].Address != "lea@client.example" {
		t.Fatalf("%+v", one)
	}
	two := r.save(ben, inputs{"draft": one.Draft, "version": 1, "text": "Hello Léa,\nÀ bientôt.", "cc": "Tom <tom@client.example>, TOM@client.example; zoe@client.example"})
	if two.Version != 2 || len(two.Quoted.Cc) != 2 || two.Quoted.To[0].Address != "lea@client.example" {
		t.Fatalf("%+v", two)
	}
	raws := r.raws("Drafts")
	if len(raws) != 1 {
		t.Fatalf("%d copies of the draft", len(raws))
	}
	m, text := bodyText(t, raws[0])
	if !regexp.MustCompile(`^Hello Léa,\nÀ bientôt\.\n\nOn \d{4}-\d\d-\d\d \d\d:\d\d UTC, Lea Martin wrote:\n> It is\n> wrong\n$`).MatchString(text) || m.Header.Get("In-Reply-To") != "<msg-1>" || m.Header.Get("From") != "<"+benAddress+">" {
		t.Errorf("%v %q", m.Header, text)
	}
	o := r.opened(ben, inputs{"messages": one.Draft}).Messages[0]
	if o.Draft == nil || o.Draft.Draft != one.Draft || o.Draft.Version != 2 || o.Draft.Answers != id || o.Quoted.Text != "Hello Léa,\nÀ bientôt." || !strings.HasSuffix(o.Draft.Quote, "> wrong") {
		t.Errorf("%+v", o)
	}
	l := r.listOf(ben, drafts)
	if l.Drafts != 1 || len(l.Conversations) != 1 || l.Conversations[0].Draft != one.Draft || l.Conversations[0].Version != 2 {
		t.Errorf("%+v", l)
	}
	r.refuses(ben, "save_draft", inputs{"draft": one.Draft, "version": 1, "text": "x"}, "changed elsewhere")
	r.refuses(ben, "save_draft", inputs{"draft": strings.Repeat("A", 26), "version": 1}, "no longer in your mailbox")

	var gone struct {
		Undo []struct{ Messages, To string }
	}
	r.ask(ben, "move", inputs{"messages": one.Draft, "to": "trash"}, &gone)
	if len(gone.Undo) != 1 || r.listOf(ben, drafts).Drafts != 0 {
		t.Fatalf("%+v", gone)
	}
	r.ask(ben, "move", inputs{"messages": gone.Undo[0].Messages, "to": gone.Undo[0].To}, nil)
	if r.listOf(ben, drafts).Drafts != 1 {
		t.Error("the draft did not come back")
	}
}

func TestASaveDoneTwiceIsOneDraft_Integration(t *testing.T) {
	r := connected(t)
	one := r.save(ben, inputs{"to": "lea@client.example", "text": "a"})
	n := 0
	r.mail.set(func() {
		r.mail.at["append"] = func(string) error {
			if n++; n == 1 {
				return errDropped // after it was written
			}
			return nil
		}
	})
	two := r.save(ben, inputs{"draft": one.Draft, "version": 1, "text": "b"})
	if two.Version != 2 || n != 1 || len(r.raws("Drafts")) != 1 {
		t.Errorf("version %d, written %d times, %d copies", two.Version, n, len(r.raws("Drafts")))
	}
}

func TestAnAgentPreparesAndNeverSends_Integration(t *testing.T) {
	r := connected(t)
	d := r.save(vera, inputs{"to": "lea@client.example", "subject": "Invoice", "text": "Hello"})
	if c := r.listOf(ben, drafts).Conversations[0]; c.PreparedBy != officeexttest.AgentName {
		t.Errorf("prepared by %q", c.PreparedBy)
	}
	d = r.save(vera, inputs{"draft": d.Draft, "version": d.Version, "text": "Hello Léa"})
	for _, key := range []string{"send", "cancel_send", "attach"} {
		r.refuses(vera, key, inputs{"draft": d.Draft, "version": d.Version}, "Only the person")
	}
	d = r.save(ben, inputs{"draft": d.Draft, "version": d.Version, "text": "Mine"})
	if c := r.listOf(ben, drafts).Conversations[0]; c.PreparedBy != "" {
		t.Errorf("still prepared by %q", c.PreparedBy)
	}
	r.refuses(vera, "save_draft", inputs{"draft": d.Draft, "version": d.Version, "text": "x"}, "The person wrote this draft")
	if len(r.smtp.sent()) != 0 {
		t.Error("something left")
	}
}

func TestADraftOfAnotherProgramIsTaken_Integration(t *testing.T) {
	r := connected(t)
	must(t, r.mail.boxes[benAddress].Create("Drafts", nil))
	r.mail.put(benAddress, "Drafts", letter{From: benAddress, To: "lea@client.example", Subject: "Invoice", Text: "Hello", Files: []attached{{Name: "offer.pdf", Type: "application/pdf", Data: []byte("%PDF")}}}.String())
	id := r.first(ben, drafts)
	r.refuses(ben, "send", inputs{"draft": id, "version": 0}, "Save the draft first")
	d := r.save(ben, inputs{"draft": id, "text": "Hello Léa"})
	if len(d.Quoted.Files) != 1 || d.Quoted.Files[0].Name != "offer.pdf" || d.Subject != "Invoice" || len(r.raws("Drafts")) != 1 {
		t.Errorf("%+v", d)
	}
}

func TestTheLimitsOfADraft_Integration(t *testing.T) {
	r := connected(t)
	many := func(n int) string {
		var all []string
		for i := range n {
			all = append(all, fmt.Sprintf("p%d@client.example", i))
		}
		return strings.Join(all, ",")
	}
	d := r.save(ben, inputs{"to": many(maxRecipients - 1), "cc": "lea@client.example", "subject": strings.Repeat("é", maxSubject)})
	at := inputs{"draft": d.Draft, "version": d.Version}
	with := func(k string, v any) inputs {
		in := inputs{k: v}
		for k, v := range at {
			in[k] = v
		}
		return in
	}
	r.refuses(ben, "save_draft", with("to", many(maxRecipients)), "51 recipients; the limit is 50")
	r.refuses(ben, "save_draft", with("subject", strings.Repeat("é", maxSubject+1)), "501 characters; the limit is 500")
	r.refuses(ben, "save_draft", with("to", "lea@client.example, nobody"), "not complete")
	r.refuses(ben, "save_draft", with("to", "léa@client.example"), "Address 1")

	r.refuses(ben, "save_draft", with("text", strings.Repeat("a", maxText+1)), "60001 characters; the limit is 60000")
	d = r.save(ben, with("text", strings.Repeat("a", maxText)))
	if o := r.opened(ben, inputs{"messages": d.Draft}).Messages[0]; len(o.Quoted.Text) != maxText || o.Next != 0 {
		t.Errorf("%d characters came back", len(o.Quoted.Text))
	}
}

func TestFilesAndTheSizeOfAnEmail_Integration(t *testing.T) {
	r := connected(t)
	d := r.save(ben, inputs{"to": "lea@client.example", "text": "Hello"})
	attach := func(remove string, sizes ...int) *officeexttest.Run {
		var ids []string
		for i, n := range sizes {
			ids = append(ids, r.in.PickFile(ben, fmt.Sprintf("offer %d.pdf", i), []byte(strings.Repeat("a", n))))
		}
		return r.run(ben, "attach", inputs{"draft": d.Draft, "version": d.Version, "files": ids, "remove": remove})
	}
	over := maxEmail/78*57 + 1
	if run := attach("", over); run.Status() != officeexttest.Failed || !strings.Contains(run.Sentence(), "the limit is 25 MB") {
		t.Fatalf("%s %q", run.Status(), run.Sentence())
	}
	// The largest file that leaves room for the text and the headers.
	run := attach("", over-2000, 3)
	if run.Status() != officeexttest.Done {
		t.Fatalf("%q\n%s", run.Sentence(), r.logs)
	}
	o := r.opened(ben, inputs{"messages": d.Draft}).Messages[0]
	if len(o.Quoted.Files) != 2 || o.Draft.Version != 2 {
		t.Fatalf("%+v", o)
	}
	d.Version = 2
	if run := attach("", 4000); run.Status() != officeexttest.Failed {
		t.Error("an email over 25 MB was kept")
	}
	if run := attach("9"); run.Status() != officeexttest.Failed {
		t.Error("a file that is not there was taken out")
	}
	r.work()
	r.ask(ben, "send", inputs{"draft": d.Draft, "version": 2}, nil)
	r.filed()
	if got := r.smtp.sent(); len(got) != 1 || len(got[0].Raw) > maxEmail || len(got[0].Raw) < maxEmail-10_000 {
		t.Fatalf("%d emails left", len(got))
	}
	if n := len(r.raws("Sent")); n != 1 {
		t.Errorf("%d copies in Sent", n)
	}

	d = r.save(ben, inputs{"to": "lea@client.example"})
	sizes := slices.Repeat([]int{1}, 10)
	for range maxFiles / 10 {
		must(t, statusOf(attach("", sizes...)))
		d.Version++
	}
	if run := attach("", 1); !strings.Contains(run.Sentence(), "21 files; the limit is 20") {
		t.Errorf("%q", run.Sentence())
	}
	must(t, statusOf(attach("2 3")))
	if n := len(r.opened(ben, inputs{"messages": d.Draft}).Messages[0].Quoted.Files); n != maxFiles-2 {
		t.Errorf("%d files", n)
	}
}

func statusOf(run *officeexttest.Run) error {
	if run.Status() != officeexttest.Done {
		return fmt.Errorf("%s: %s", run.Status(), run.Sentence())
	}
	return nil
}

// written is a draft that is ready to be sent.
func (r *rig) written() saved {
	r.t.Helper()
	return r.save(ben, inputs{"to": "Lea Martin <lea@client.example>", "cc": "tom@client.example", "bcc": "zoe@client.example", "subject": "Invoice: à voir", "text": "Hello\n.\nBye"})
}

func (r *rig) send(d saved) {
	r.t.Helper()
	r.ask(ben, "send", inputs{"draft": d.Draft, "version": d.Version}, nil)
}

func TestAnEmailLeavesOnce_Integration(t *testing.T) {
	r := connected(t)
	r.mail.put(benAddress, "INBOX", letter{ID: "msg-1", Subject: "Invoice", Text: " "}.String())
	id := r.first(ben, inbox)
	d := r.save(ben, inputs{"answers": id, "text": "Hello\n.\nBye", "bcc": "zoe@client.example"})
	r.work()
	r.send(d)
	r.filed()
	got := r.smtp.sent()
	if len(got) != 1 || !slices.Equal(got[0].To, []string{"TO:<lea@client.example>", "TO:<zoe@client.example>"}) {
		t.Fatalf("%+v", got)
	}
	m, text := bodyText(t, got[0].Raw)
	if text != "Hello\n.\nBye\n" || m.Header.Get("Message-Id") != "<"+strings.ToLower(d.Draft)+"@acme.test>" || m.Header.Get("Bcc") != "" || strings.Contains(got[0].Raw, "X-Office") || m.Header.Get("References") != "<msg-1>" {
		t.Errorf("%v %q", m.Header, text)
	}
	copies := r.raws("Sent")
	if len(copies) != 1 || len(r.raws("Drafts")) != 0 {
		t.Fatalf("%d in Sent, %d in Drafts", len(copies), len(r.raws("Drafts")))
	}
	if m, _ := bodyText(t, copies[0]); m.Header.Get("Bcc") == "" || strings.Contains(copies[0], "X-Office") {
		t.Errorf("the copy: %v", m.Header)
	}
	if !r.listOf(ben, inbox).Conversations[0].Messages[0].Answered {
		t.Error("the email is not marked as answered")
	}
	r.becomes("sent")
	r.refuses(ben, "send", inputs{"draft": d.Draft, "version": d.Version}, "no longer in your mailbox")
	r.refuses(ben, "cancel_send", inputs{"draft": d.Draft}, "too late")
	if n := r.number(`SELECT n FROM {prefix}_sent_days`); n != 1 {
		t.Errorf("%d emails counted", n)
	}
	r.sql(`UPDATE {prefix}_sent_days SET day = day - 1`)
	r.sql(`UPDATE {prefix}_sends SET ended_at = now() - interval '61 minutes'`)
	r.x.sendSoon()
	until(t, "the count and the sending are erased", func() bool {
		return r.number(`SELECT (SELECT count(*) FROM {prefix}_sent_days) + (SELECT count(*) FROM {prefix}_sends)`) == 0
	})
}

func TestUndo_Integration(t *testing.T) {
	r := connected(t)
	r.x.undo = time.Hour
	r.work()
	d := r.written()
	r.send(d)
	l := r.listOf(ben, inbox)
	if len(l.Sendings) != 1 || l.Sendings[0].State != stateWaiting || l.Sendings[0].UndoFor <= 0 {
		t.Fatalf("%+v", l.Sendings)
	}
	at := inputs{"draft": d.Draft, "version": d.Version, "text": "x"}
	r.refuses(ben, "save_draft", at, "being sent")
	r.refuses(vera, "save_draft", at, "being sent")
	r.refuses(ben, "send", inputs{"draft": d.Draft, "version": d.Version}, "being sent")
	r.refuses(ben, "move", inputs{"messages": d.Draft, "to": "trash"}, "being sent")
	r.ask(ben, "cancel_send", inputs{"draft": d.Draft}, nil)
	r.save(ben, at)
	if r.states() != "" || len(r.smtp.sent()) != 0 {
		t.Errorf("%s, %d left", r.states(), len(r.smtp.sent()))
	}
	if undoTime != 10*time.Second {
		t.Error("undo is for 10 seconds")
	}
}

func TestUndoWhileTheServerIsAsked_Integration(t *testing.T) {
	r := connected(t)
	d := r.written()
	reached, goOn := make(chan struct{}), make(chan struct{})
	r.smtp.set(func() { r.smtp.at["recipient"] = func() { reached <- struct{}{}; <-goOn } })
	r.work()
	r.send(d)
	<-reached
	r.ask(ben, "cancel_send", inputs{"draft": d.Draft}, nil)
	r.smtp.set(func() { delete(r.smtp.at, "recipient") })
	close(goOn)
	r.stop()
	if len(r.smtp.sent()) != 0 || r.states() != "" || r.listOf(ben, drafts).Drafts != 1 {
		t.Error("it left after Undo")
	}
}

func TestAServerThatGoesSilent_Integration(t *testing.T) {
	for _, how := range []string{"drop", "mute"} {
		for _, step := range []string{"greeting", "hello", "login", "sender", "recipient", "data"} {
			t.Run(how+" at "+step, func(t *testing.T) {
				r := connected(t)
				r.x.step = 200 * time.Millisecond
				d := r.written()
				r.smtp.set(func() { r.smtp.say[step] = how })
				r.work()
				r.send(d)
				until(t, "it is tried again", func() bool { return r.number(`SELECT COALESCE(max(attempts), 0) FROM {prefix}_sends`) > 2 })
				if len(r.smtp.sent()) != 0 {
					t.Fatal("it left")
				}
				r.smtp.set(func() { delete(r.smtp.say, step) })
				r.filed()
				if n := len(r.smtp.sent()); n != 1 {
					t.Errorf("it left %d times", n)
				}
				if n := r.number(`SELECT n FROM {prefix}_sent_days`); n != 1 {
					t.Errorf("%d counted", n)
				}
			})
		}
	}
	t.Run("in the middle of the email", func(t *testing.T) {
		r := connected(t)
		// More than the connection holds, for the service to see it end.
		d := r.save(ben, inputs{"to": "lea@client.example"})
		run := r.run(ben, "attach", inputs{"draft": d.Draft, "version": 1, "files": []string{r.in.PickFile(ben, "offer.pdf", make([]byte, 16<<20))}})
		must(t, statusOf(run))
		d.Version = 2
		r.smtp.set(func() { r.smtp.say["body"] = "drop" })
		r.work()
		r.send(d)
		until(t, "it is tried again", func() bool { return r.number(`SELECT COALESCE(max(attempts), 0) FROM {prefix}_sends`) > 2 })
		r.smtp.set(func() { delete(r.smtp.say, "body") })
		r.filed()
		if n := len(r.smtp.sent()); n != 1 {
			t.Errorf("it left %d times", n)
		}
	})
	t.Run("mute at end", func(t *testing.T) {
		r := connected(t)
		r.x.answer = 50 * time.Millisecond
		d := r.written()
		r.smtp.set(func() { r.smtp.say["end"] = "mute" })
		r.work()
		r.send(d)
		r.becomes("unsure")
		r.stop()
		r.work()
		r.x.sendSoon()
		if len(r.smtp.sent()) != 1 || r.states() != "unsure" {
			t.Error("it was sent again by itself")
		}
	})
	t.Run("end", func(t *testing.T) {
		r := connected(t)
		d := r.written()
		r.smtp.set(func() { r.smtp.say["end"] = "drop" })
		r.work()
		r.send(d)
		r.becomes("unsure")
		r.smtp.set(func() { delete(r.smtp.say, "end") })
		r.stop()
		r.work()
		if len(r.smtp.sent()) != 1 || r.states() != "unsure" {
			t.Fatal("it was sent again by itself")
		}
		r.refuses(ben, "send", inputs{"draft": d.Draft, "version": d.Version}, "may have been sent")
		r.refuses(ben, "cancel_send", inputs{"draft": d.Draft}, "too late")
		r.refuses(ben, "save_draft", inputs{"draft": d.Draft, "version": d.Version, "text": "x"}, "being sent")
		r.ask(ben, "send", inputs{"draft": d.Draft, "version": d.Version, "again": true}, nil)
		r.filed()
		got := r.smtp.sent()
		one, _ := bodyText(t, got[0].Raw)
		two, _ := bodyText(t, got[1].Raw)
		if len(got) != 2 || one.Header.Get("Message-Id") != two.Header.Get("Message-Id") {
			t.Errorf("%d left, as %s and %s", len(got), one.Header.Get("Message-Id"), two.Header.Get("Message-Id"))
		}
	})
}

func TestItWasSent_Integration(t *testing.T) {
	r := connected(t)
	d := r.written()
	r.refuses(ben, "cancel_send", inputs{"draft": d.Draft, "sent": true}, "may have been sent")
	r.smtp.set(func() { r.smtp.say["end"] = "drop" })
	r.work()
	r.send(d)
	r.becomes("unsure")
	r.ask(ben, "cancel_send", inputs{"draft": d.Draft, "sent": true}, nil)
	r.filed()
	if len(r.smtp.sent()) != 1 || len(r.raws("Sent")) != 1 || len(r.raws("Drafts")) != 0 {
		t.Errorf("%d left, %d in Sent, %d in Drafts", len(r.smtp.sent()), len(r.raws("Sent")), len(r.raws("Drafts")))
	}
}

func TestAnEmailThatIsRefusedStaysADraft_Integration(t *testing.T) {
	for step, want := range map[string]struct{ said, state string }{
		"login":     {"535 no lea@client.example", "failed login"},
		"sender":    {"550 no", "failed refused"},
		"recipient": {"550 no lea@client.example", "failed recipient"},
		"data":      {"554 no", "failed refused"},
		"end":       {"552 too large", "failed too_large"},
	} {
		t.Run(step, func(t *testing.T) {
			r := connected(t)
			d := r.written()
			r.smtp.set(func() { r.smtp.say[step] = want.said })
			r.work()
			r.send(d)
			r.becomes(want.state)
			l := r.listOf(ben, drafts)
			if len(r.smtp.sent()) != 0 || l.Drafts != 1 || (l.Sendings[0].Recipient == 1) != (step == "recipient") {
				t.Errorf("%+v", l.Sendings)
			}
			if n := r.number(`SELECT COALESCE(sum(n), 0)::int FROM {prefix}_sent_days`); n != 0 {
				t.Errorf("%d counted", n)
			}
			r.smtp.set(func() { delete(r.smtp.say, step) })
			d = r.save(ben, inputs{"draft": d.Draft, "version": d.Version, "text": "Better"})
			r.send(d)
			r.filed()
			if len(r.smtp.sent()) != 1 {
				t.Error("Try again did not send it")
			}
		})
	}
	t.Run("size", func(t *testing.T) {
		r := connected(t)
		d := r.written()
		r.smtp.set(func() { r.smtp.size = 10 })
		r.work()
		r.send(d)
		r.becomes("failed too_large")
	})
	t.Run("for a quarter of an hour", func(t *testing.T) {
		r := connected(t)
		d := r.written()
		r.smtp.set(func() { r.smtp.say["sender"] = "451 later" })
		r.x.undo = time.Hour
		r.send(d)
		r.sql(`UPDATE {prefix}_sends SET asked_at = now() - interval '16 minutes', next_at = now()`)
		r.work()
		r.becomes("failed unreachable")
	})
	t.Run("changed elsewhere", func(t *testing.T) {
		r := connected(t)
		d := r.written()
		r.x.undo = time.Hour
		r.send(d)
		r.mail.put(benAddress, "Drafts", strings.Replace(r.raws("Drafts")[0], d.Draft+".1.", d.Draft+".2.", 1)+"more")
		r.sql(`UPDATE {prefix}_sends SET next_at = now()`)
		r.work()
		r.becomes("failed changed")
		if len(r.smtp.sent()) != 0 {
			t.Error("a text nobody approved left")
		}
	})
}

// A stop of the service in each state of a sending, as the table shows it.
func TestAStoppedServiceGoesOn_Integration(t *testing.T) {
	const died = `, lease = 'dead', lease_until = now() - interval '1 second'`
	for state, want := range map[string]struct {
		set   string
		left  int
		state string
	}{
		"waiting":           {`state = 'waiting'`, 1, "sent"},
		"opening":           {`state = 'opening'` + died, 1, "sent"},
		"handing":           {`state = 'handing'` + died, 0, "unsure"},
		"sent, not in Sent": {`state = 'sent', ended_at = now()` + died, 0, "sent"},
	} {
		t.Run(state, func(t *testing.T) {
			r := connected(t)
			d := r.written()
			r.x.undo = time.Hour
			r.send(d)
			r.sql(`UPDATE {prefix}_sends SET next_at = now(), ` + want.set)
			r.work()
			if want.state == "sent" {
				r.filed()
				if len(r.raws("Sent")) != 1 || len(r.raws("Drafts")) != 0 {
					t.Error("the copy is not in Sent")
				}
			}
			r.becomes(want.state)
			r.stop()
			if n := len(r.smtp.sent()); n != want.left {
				t.Errorf("it left %d times, want %d", n, want.left)
			}
		})
	}
	// A deploy in the middle: what is given goes to its end, the rest waits.
	for _, step := range []string{"hello", "recipient", "data", "end"} {
		t.Run("a deploy at "+step, func(t *testing.T) {
			r := connected(t)
			d := r.written()
			reached, goOn := make(chan struct{}, 9), make(chan struct{})
			r.smtp.set(func() { r.smtp.at[step] = func() { reached <- struct{}{}; <-goOn } })
			r.work()
			r.send(d)
			<-reached
			stopped := make(chan struct{})
			go func() { r.stop(); close(stopped) }()
			if step == "hello" || step == "recipient" {
				<-stopped
				close(goOn)
			} else {
				close(goOn)
				<-stopped
			}
			r.sql(`UPDATE {prefix}_sends SET next_at = now()`)
			r.work()
			r.filed()
			r.stop()
			if n := len(r.smtp.sent()); n != 1 || len(r.raws("Sent")) != 1 {
				t.Errorf("it left %d times, %d in Sent", n, len(r.raws("Sent")))
			}
		})
	}
}

// Two services on one database, as during a deploy, and one that slept through
// its lease.
func TestTwoServicesSendEachEmailOnce_Integration(t *testing.T) {
	r := connected(t)
	const emails = 12
	r.x.undo = time.Hour
	for range emails {
		r.send(r.written())
	}
	other := newService(r.x.db, r.x.log)
	other.imapPort, other.smtpPorts, other.names = r.x.imapPort, r.x.smtpPorts, r.x.names
	other.retry, other.every = r.x.retry, r.x.every
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	r.sql(`UPDATE {prefix}_sends SET next_at = now()`)
	go func() { defer close(done); _ = other.Work(ctx, r.all) }()
	r.work()
	until(t, "all are in Sent", func() bool {
		return r.number(`SELECT count(*) FROM {prefix}_sends WHERE state = 'sent' AND filed`) == emails
	})
	cancel()
	<-done
	r.stop()
	ids := map[string]int{}
	for _, m := range r.smtp.sent() {
		head, _ := bodyText(t, m.Raw)
		ids[head.Header.Get("Message-Id")]++
	}
	if len(ids) != emails || len(r.smtp.sent()) != emails || len(r.raws("Sent")) != emails {
		t.Errorf("%d emails left %d times, %d in Sent", len(ids), len(r.smtp.sent()), len(r.raws("Sent")))
	}
}

func TestALeaseThatEndedGivesNothing_Integration(t *testing.T) {
	r := connected(t)
	r.send(r.written())
	slow, ok, err := r.x.db.claim(t.Context())
	if must(t, err); !ok {
		t.Fatal("nothing to send")
	}
	r.sql(`UPDATE {prefix}_sends SET lease_until = now() - interval '1 second'`)
	if err := r.x.db.handOver(t.Context(), slow); !errors.Is(err, errTakenBack) {
		t.Errorf("a lease that ended: %v", err)
	}
	_, err = r.x.db.sweep(t.Context())
	must(t, err)
	next, ok, err := r.x.db.claim(t.Context())
	if must(t, err); !ok {
		t.Fatal("it was not taken up again")
	}
	if err := r.x.db.handOver(t.Context(), slow); !errors.Is(err, errTakenBack) {
		t.Errorf("a lease another has: %v", err)
	}
	must(t, r.x.db.handOver(t.Context(), next))
	if err := r.x.db.handOver(t.Context(), next); !errors.Is(err, errTakenBack) {
		t.Errorf("given twice: %v", err)
	}
	r.sql(`UPDATE {prefix}_sends SET lease_until = now() - interval '1 second'`)
	_, err = r.x.db.sweep(t.Context())
	must(t, err)
	if _, ok, _ := r.x.db.claim(t.Context()); ok || r.states() != "unsure" {
		t.Errorf("after it was given: %s", r.states())
	}
}

func TestTheCopyInSentIsTriedAgain_Integration(t *testing.T) {
	r := connected(t)
	d := r.written()
	n := 0
	r.mail.set(func() {
		r.mail.at["append"] = func(folder string) error {
			if n++; n < 3 {
				return errDropped // written, and nobody knows
			}
			return nil
		}
	})
	r.work()
	r.send(d)
	r.filed()
	if len(r.raws("Sent")) != 1 || len(r.raws("Drafts")) != 0 || len(r.smtp.sent()) != 1 {
		t.Errorf("%d in Sent, %d in Drafts, %d left", len(r.raws("Sent")), len(r.raws("Drafts")), len(r.smtp.sent()))
	}
}

func TestTheEmailsOfADay_Integration(t *testing.T) {
	r := connected(t)
	r.sql(`INSERT INTO {prefix}_sent_days SELECT installation_id, connection_id, (now() AT TIME ZONE 'UTC')::date, $1 FROM {prefix}_mailboxes`, maxSentADay-1)
	r.x.undo = time.Hour
	one, two := r.written(), r.written()
	r.send(one)
	r.send(two)
	r.sql(`UPDATE {prefix}_sends SET next_at = now()`)
	r.work()
	until(t, "both came to an end", func() bool { s := r.states(); return s == "sent,failed day" || s == "failed day,sent" })
	if n := len(r.smtp.sent()); n != 1 {
		t.Errorf("%d left", n)
	}
	r.refuses(ben, "send", inputs{"draft": r.written().Draft, "version": 1}, "200 emails today")
}

func TestWhatCannotBeSent_Integration(t *testing.T) {
	r := connected(t)
	d := r.save(ben, inputs{"text": "Hello"})
	r.refuses(ben, "send", inputs{"draft": d.Draft, "version": 1}, "Say who")
	d = r.save(ben, inputs{"to": "lea@client.example"})
	r.refuses(ben, "send", inputs{"draft": d.Draft, "version": 1}, "is empty")
	r.refuses(ben, "send", inputs{"draft": d.Draft, "version": 7}, "changed elsewhere")
}

func TestHeadersCannotBeAdded(t *testing.T) {
	d := draft{ID: strings.Repeat("A", 26), Version: 1, Save: "B", Subject: "Hello\r\nBcc: x@evil.example", InReplyTo: "a>\r\nX: 1", Text: "x"}
	var b strings.Builder
	must(t, d.writer(account{Address: benAddress, Name: "Ben\r\nX: 1"}, time.Now())(&b))
	m, err := mail.ReadMessage(strings.NewReader(b.String()))
	must(t, err)
	subject, _ := new(mime.WordDecoder).DecodeHeader(m.Header.Get("Subject"))
	if m.Header.Get("Bcc") != "" || m.Header.Get("X") != "" || !strings.HasPrefix(subject, "Hello") {
		t.Errorf("%v", m.Header)
	}
}
