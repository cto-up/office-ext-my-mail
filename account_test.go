package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	officeext "github.com/cto-up/office-ext-go"
	"github.com/emersion/go-imap/v2"

	"github.com/cto-up/office-ext-go/officeexttest"
)

func TestConnect_Integration(t *testing.T) {
	r := newRig(t)
	refused := func(field, words string, change func(map[string]any)) {
		t.Helper()
		a := r.in.CheckConnection(settings(benAddress, change))
		if a.OK || a.Problem == nil || a.Problem.Field != field || !strings.Contains(a.Problem.Message["en"], words) || a.Problem.Message["fr"] == "" {
			t.Errorf("%+v, want %s: %s", a.Problem, field, words)
		}
		if a, _ := r.in.TryConnect(ben, settings(benAddress, change)); a != nil {
			t.Error("it was connected")
		}
	}
	set := func(key, value string) func(map[string]any) { return func(s map[string]any) { s[key] = value } }
	refused("password", "refused this address and this password", set("password", "wrong"))
	refused("address", "Type your email address", set("address", "ben"))
	refused("imapHost", "not found from your address", set("imapHost", ""))
	refused("smtpHost", "not found from your address", set("smtpHost", ""))
	refused("imapHost", "server's name only", set("imapHost", "https://mail.acme.test"))
	refused("imapHost", "did not prove", set("imapHost", "other.acme.test"))
	refused("password", "characters; the limit is 200", set("password", strings.Repeat("x", maxPassword+1)))
	refused("name", "characters; the limit is 100", set("name", strings.Repeat("x", maxOwnName+1)))
	refused("account", "Sign in with Microsoft", set("imapHost", microsoft))
	allowPrivate(false)
	refused("imapHost", "does not answer", func(map[string]any) {})
	allowPrivate(true)
	r.smtp.set(func() { r.smtp.accounts[benAddress] = "other" })
	refused("password", "for sending", func(map[string]any) {})
	r.smtp.set(func() { r.smtp.accounts[benAddress] = password })
	if n := r.number(`SELECT count(*) FROM {prefix}_mailboxes`); n != 0 {
		t.Errorf("%d mailboxes were kept", n)
	}

	if a := r.in.CheckConnection(settings(benAddress)); !a.OK {
		t.Fatalf("%+v", a.Problem)
	}
	account := r.in.Connect(ben, settings(benAddress))
	r.listOf(ben, inbox)
	r.x.undo = time.Hour
	r.send(r.written())
	account.Disconnect()
	if n := r.number(`SELECT (SELECT count(*) FROM {prefix}_mailboxes) + (SELECT count(*) FROM {prefix}_sends) + (SELECT count(*) FROM {prefix}_connections)`); n != 0 {
		t.Errorf("%d rows are left", n)
	}
	until(t, "the connection is closed", func() bool { r.mail.mu.Lock(); defer r.mail.mu.Unlock(); return r.mail.open == 0 })
	r.in.Connect(ben, settings(benAddress))
	r.in.Erase()
	if n := r.number(`SELECT count(*) FROM {prefix}_mailboxes`); n != 0 {
		t.Errorf("%d mailboxes outlived the extension", n)
	}
}

func TestErasingOneOrganizationLeavesTheOthers_Integration(t *testing.T) {
	r := newRig(t)
	second := r.office.Install(nil)
	r.in.Connect(ben, settings(benAddress))
	second.Connect(ana, settings(anaAddress))
	officeexttest.EraseOne(t, r.in, second, func(in *officeexttest.Installation) int {
		return r.number(`SELECT ((SELECT count(*) FROM {prefix}_mailboxes WHERE installation_id = $1) + (SELECT count(*) FROM {prefix}_connections WHERE installation_id = $1))::int`, in.ID)
	})
}

func TestTheOtherPortAndTheOtherSignIn_Integration(t *testing.T) {
	r := newRig(t)
	closed, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	must(t, closed.Close())
	r.x.smtpPorts[0] = closed.Addr().(*net.TCPAddr).Port
	r.smtp.set(func() { r.smtp.noTLS = true })
	if a := r.in.CheckConnection(settings(benAddress)); a.OK || r.smtp.logins != 0 {
		t.Error("the password was given to a server without TLS")
	}
	r.smtp.set(func() { r.smtp.noTLS, r.smtp.auths = false, "LOGIN" })
	if a := r.in.CheckConnection(settings(benAddress)); !a.OK {
		t.Errorf("%+v", a.Problem)
	}
}

func TestAPersonNeverReachesAnothersMailbox_Integration(t *testing.T) {
	r := newRig(t)
	bens, anas := r.in.Connect(ben, settings(benAddress)), r.in.Connect(ana, settings(anaAddress))
	r.mail.put(benAddress, "INBOX", letter{ID: "msg-1", Subject: "For Ben"}.String())
	r.mail.put(anaAddress, "INBOX", letter{ID: "msg-2", To: anaAddress, Subject: "For Ana"}.String())
	id := r.first(ben, inbox)
	if l := r.listOf(ana, inbox); len(l.Conversations) != 1 || l.Conversations[0].Quoted.Subject != "For Ana" {
		t.Fatalf("Ana sees %+v", l)
	}
	if o := r.opened(ana, inputs{"messages": id}).Messages[0]; o.Quoted.Subject != "For Ana" {
		t.Errorf("an id of Ben's opens %q for Ana", o.Quoted.Subject)
	}

	list, err := r.all.List(t.Context())
	must(t, err)
	in := list[0]
	mine, err := r.all.Connections(t.Context(), in)
	must(t, err)
	of := func(id string) officeext.Connection {
		i := slices.IndexFunc(mine, func(c officeext.Connection) bool { return c.ID == id })
		return mine[i]
	}
	person := func(id string) officeext.Writer { return officeext.Writer{ID: id, Kind: officeext.WriterPerson} }
	forged := of(bens.ID)
	forged.Settings = of(anas.ID).Settings
	unknown := of(anas.ID)
	unknown.ID = "00000000-0000-4000-8000-000000000001"
	for name, run := range map[string]officeext.Run{
		"Ana with Ben's connection":                {By: person("ana"), Connection: of(bens.ID)},
		"an administrator with Ben's connection":   {By: person("admin"), Connection: of(bens.ID)},
		"an administrator without one":             {By: person("admin")},
		"Ben's connection with Ana's settings":     {By: person("ana"), Connection: forged},
		"a connection nobody made":                 {By: person("ana"), Connection: unknown},
		"Ben's connection without what it holds":   {By: person("ben"), Connection: officeext.Connection{ID: bens.ID}},
		"an agent on a connection that nobody has": {By: officeext.Writer{ID: "vera", Kind: officeext.WriterAgent}, Connection: unknown},
	} {
		for key, command := range r.x.Commands() {
			run.Input = json.RawMessage(fmt.Sprintf(`{"messages":%q,"message":%q,"text":"For","draft":"%s"}`, id, id, strings.Repeat("A", 26)))
			_, err := command(t.Context(), in, run)
			if err == nil || !strings.Contains(err.Error(), "not connected for you") && !strings.Contains(err.Error(), "Only the person") {
				t.Errorf("%s, %s: %v", name, key, err)
			}
		}
	}
}

func TestCommandsAreThoseOfTheManifest(t *testing.T) {
	var m struct {
		Provides struct {
			Commands []struct {
				Key   string
				For   []string
				Input struct {
					Properties map[string]struct {
						MaxLength int
						Maximum   int
					}
				}
			}
		}
	}
	must(t, json.Unmarshal(manifest, &m))
	commands := newService(nil, nil).Commands()
	if len(m.Provides.Commands) != len(commands) {
		t.Errorf("%d commands in the manifest, %d here", len(m.Provides.Commands), len(commands))
	}
	limits := map[string]int{"search.text": maxSearch, "save_draft.to": maxTyped, "save_draft.cc": maxTyped, "save_draft.bcc": maxTyped, "save_draft.subject": maxSubject, "save_draft.text": maxText}
	for _, c := range m.Provides.Commands {
		command := commands[c.Key]
		if command == nil {
			t.Fatalf("no command %s", c.Key)
		}
		_, err := command(t.Context(), officeext.Installation{}, officeext.Run{By: officeext.Writer{Kind: officeext.WriterAgent}})
		if refused := err != nil && strings.Contains(err.Error(), "Only the person"); refused == (c.For == nil || slices.Contains(c.For, "agents")) {
			t.Errorf("%s: for %v, and an agent gets %v", c.Key, c.For, err)
		}
		short := strings.TrimPrefix(c.Key, "ctoup_mymail_")
		for name, f := range c.Input.Properties {
			if want := limits[short+"."+name]; want > 0 && f.MaxLength+f.Maximum != want {
				t.Errorf("%s.%s: the manifest says %d, the service %d", short, name, f.MaxLength+f.Maximum, want)
			}
		}
	}
}

type fakeNames struct {
	mx  map[string]string
	srv map[string]*net.SRV
}

func (f fakeNames) LookupMX(_ context.Context, domain string) ([]*net.MX, error) {
	if f.mx[domain] == "" {
		return nil, io.EOF
	}
	return []*net.MX{{Host: f.mx[domain]}}, nil
}

func (f fakeNames) LookupSRV(_ context.Context, service, _, domain string) (string, []*net.SRV, error) {
	if s := f.srv[service+"."+domain]; s != nil {
		return "", []*net.SRV{s}, nil
	}
	return "", nil, io.EOF
}

func TestServersAreFoundFromTheAddress(t *testing.T) {
	x := newService(nil, nil)
	r := &rig{t: t, x: x}
	r.webServer(func(w http.ResponseWriter, req *http.Request) {
		if req.Host != "autoconfig.acme.test" || req.URL.RawQuery != "" {
			http.NotFound(w, req)
			return
		}
		_, _ = io.WriteString(w, `<clientConfig><emailProvider id="acme.test">
			<incomingServer type="pop3"><hostname>pop.acme.test</hostname><port>995</port><socketType>SSL</socketType></incomingServer>
			<incomingServer type="imap"><hostname>plain.acme.test</hostname><port>143</port><socketType>plain</socketType></incomingServer>
			<incomingServer type="imap"><hostname>in.acme.test</hostname><port>993</port><socketType>SSL</socketType></incomingServer>
			<outgoingServer type="smtp"><hostname>out.acme.test</hostname><port>587</port><socketType>STARTTLS</socketType></outgoingServer>
			</emailProvider></clientConfig>`)
	})
	x.names = fakeNames{
		mx: map[string]string{"shop.example": "mta-gw.infomaniak.ch.", "work.example": "aspmx.l.google.com.", "corp.example": "corp-example.mail.protection.outlook.com.", "ovh.example": "mx1.mail.ovh.net.", "fake.example": "notgoogle.com."},
		srv: map[string]*net.SRV{
			"imaps.srv.example": {Target: "imap.srv.example.", Port: 993}, "submission.srv.example": {Target: "smtp.srv.example.", Port: 587},
			"imaps.away.example": {Target: "imap.elsewhere.example.", Port: 993},
		},
	}
	for address, want := range map[string]servers{
		"a@ik.me":        {"mail.infomaniak.com", "mail.infomaniak.com"},
		"a@Gmail.com":    {gmail, "smtp.gmail.com"},
		"a@orange.fr":    {"imap.orange.fr", "smtp.orange.fr"},
		"a@free.fr":      {"imap.free.fr", "smtp.free.fr"},
		"a@icloud.com":   {"imap.mail.me.com", "smtp.mail.me.com"},
		"a@fastmail.com": {"imap.fastmail.com", "smtp.fastmail.com"},
		"a@shop.example": {"mail.infomaniak.com", "mail.infomaniak.com"},
		"a@work.example": {gmail, "smtp.gmail.com"},
		"a@ovh.example":  {"ssl0.ovh.net", "ssl0.ovh.net"},
		"a@acme.test":    {"in.acme.test", "out.acme.test"},
		"a@srv.example":  {"imap.srv.example", "smtp.srv.example"},
		"a@fake.example": {},
		"a@away.example": {},
		"a@corp.example": {microsoft, "smtp.office365.com"},
		"a@outlook.com":  {microsoft, "smtp.office365.com"},
	} {
		got, err := x.find(t.Context(), account{Address: address})
		if got != want || (err != nil) != (want == servers{} || want.IMAP == microsoft) {
			t.Errorf("%s: %+v, %v", address, got, err)
		}
	}
	x.web = publicWeb()
	if got, _ := x.find(t.Context(), account{Address: "a@acme.test"}); got.IMAP != "" {
		t.Error("a private address was asked")
	}
}

func TestWhatAPersonReadsFits(t *testing.T) {
	all := []error{errNotTheirs, errDraftGone, errDraftLeaving, errNotAsked, errListIsAway, tooLarge(1 << 40), tooMany(1000, 50)}
	for _, f := range []fault{loginRefused, signInAgain, certificate, unreachable, tooSlow, noFolder, refused, gone, busy} {
		all = append(all, said(f))
	}
	long := strings.Repeat("a", maxHost)
	for _, p := range append(providers, provider{servers: servers{long, long}}) {
		for _, signedIn := range []bool{false, true} {
			all = append(all, explain(loginRefused, p.servers, signedIn), explain(signInAgain, p.servers, signedIn), explain(certificate, p.servers, signedIn), explainSending(reasonLogin, p.servers, signedIn))
		}
	}
	for _, err := range all {
		for lang, text := range err.(officeext.Problem).Message {
			if n := utf8.RuneCountInString(text); n > 300 {
				t.Errorf("%s: %d characters: %s", lang, n, text)
			}
		}
	}
}

func TestTheMenuSaysHowManyAreUnread_Integration(t *testing.T) {
	r := connected(t)
	last := func() int {
		n := -1
		for _, c := range r.in.PageChanges() {
			if c.Page == page && c.Count != nil {
				n = *c.Count
			}
		}
		return n
	}
	r.work()
	until(t, "the menu says 0", func() bool { return last() == 0 })
	r.mail.put(benAddress, "INBOX", letter{ID: "msg-1"}.String())
	until(t, "the menu says 1", func() bool { return last() == 1 })
	told := len(r.in.PageChanges())
	r.ask(ben, "move", inputs{"messages": r.first(ben, inbox), "to": "read"}, nil)
	until(t, "the menu says 0 again", func() bool { return last() == 0 })
	if n := len(r.in.PageChanges()); n > told+1 {
		t.Errorf("Office was told %d times of one change", n-told)
	}
}

func TestARefusedPasswordIsNotTriedAllTheTime_Integration(t *testing.T) {
	r := connected(t)
	r.x.pool.closeAll()
	r.x.every = 5 * time.Millisecond
	r.mail.set(func() {
		r.mail.logins = 0
		r.mail.at["login"] = func(string) error { return loginRefused }
	})
	r.work()
	until(t, "it was tried 3 times", func() bool { r.mail.mu.Lock(); defer r.mail.mu.Unlock(); return r.mail.logins >= 3 })
	r.x.mu.Lock()
	defer r.x.mu.Unlock()
	for _, w := range r.x.watched {
		if wait := time.Until(w.due); w.failures < 2 || wait > r.x.every<<w.failures {
			t.Errorf("%d failures, %s to wait", w.failures, wait)
		}
	}
}

func TestMoveAndTakeBack_Integration(t *testing.T) {
	r := connected(t)
	for i := range maxMoved + 1 {
		r.mail.put(benAddress, "INBOX", letter{ID: fmt.Sprintf("msg-%d", i)}.String())
	}
	id := r.first(ben, inbox)
	for _, to := range []string{"archive", "trash", "read"} {
		var a struct {
			Undo []struct{ Messages, To string }
		}
		r.ask(ben, "move", inputs{"messages": id, "to": to}, &a)
		if len(a.Undo) != 1 {
			t.Fatalf("%s: %+v", to, a)
		}
		r.ask(ben, "move", inputs{"messages": a.Undo[0].Messages, "to": a.Undo[0].To}, nil)
		if l := r.listOf(ben, inbox); l.Unread != maxMoved+1 {
			t.Errorf("%s: %d unread after Undo", to, l.Unread)
		}
		id = r.first(ben, inbox)
	}
	r.refuses(ben, "move", inputs{"messages": id, "to": "inbox"}, "cannot go there")
	r.refuses(ben, "move", inputs{"messages": id, "to": "drafts"}, "cannot go there")
	var ids []string
	after := ""
	for {
		var l listed
		r.ask(ben, "list", inputs{"after": after}, &l)
		for _, c := range l.Conversations {
			ids = append(ids, c.Messages[0].ID)
		}
		if after = l.After; after == "" {
			break
		}
	}
	r.refuses(ben, "move", inputs{"messages": strings.Join(ids, " "), "to": "trash"}, "51 emails; give 1 to 50")
	r.ask(ben, "move", inputs{"messages": strings.Join(ids[:maxMoved], " "), "to": "trash"}, nil)
	if l := r.listOf(ben, trash); l.Conversations == nil || l.Unread != 1 {
		t.Errorf("%+v", l)
	}
}

func TestConnectionsAreKeptAndBounded_Integration(t *testing.T) {
	r := connected(t)
	r.mail.set(func() { r.mail.logins = 0 })
	for range 5 {
		r.listOf(ben, inbox)
	}
	if r.mail.logins != 1 {
		t.Errorf("%d connections for 5 lists", r.mail.logins)
	}
	b, err := r.x.boxOfTest(r)
	must(t, err)
	// A server that closed the connection meanwhile is asked again.
	r.mail.set(func() {
		n := 0
		r.mail.at["fetch"] = func(string) error {
			if n++; n == 1 {
				return errDropped
			}
			return nil
		}
	})
	r.mail.put(benAddress, "INBOX", letter{ID: "msg-1"}.String())
	if l := r.listOf(ben, inbox); len(l.Conversations) != 1 {
		t.Error("the list is empty")
	}

	var mu sync.Mutex
	now, most := 0, 0
	free := make(chan struct{})
	full := sync.OnceFunc(func() { close(free) })
	var wg sync.WaitGroup
	for range 3 * maxOpenEach {
		wg.Go(func() {
			err := r.x.pool.with(t.Context(), b, func(*session) error {
				mu.Lock()
				now++
				most = max(most, now)
				if now == maxOpenEach {
					full()
				}
				mu.Unlock()
				<-free
				mu.Lock()
				now--
				mu.Unlock()
				return nil
			})
			if err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if most != maxOpenEach {
		t.Errorf("%d connections at once", most)
	}
	r.x.pool.idleFor = time.Millisecond
	r.listOf(ben, inbox)
	r.x.pool.forget(b.key)
	until(t, "they are closed", func() bool { r.mail.mu.Lock(); defer r.mail.mu.Unlock(); return r.mail.open == 0 })
	r.x.pool.mu.Lock()
	defer r.x.pool.mu.Unlock()
	if r.x.pool.total != 0 || len(r.x.pool.open) != 0 {
		t.Errorf("%d are counted", r.x.pool.total)
	}
}

func TestAMailServerThatNeverAnswers_Integration(t *testing.T) {
	r := connected(t)
	r.listOf(ben, inbox)
	b, err := r.x.boxOfTest(r)
	must(t, err)
	hold := make(chan struct{})
	defer close(hold)
	r.mail.put(benAddress, "INBOX", letter{ID: "msg-1"}.String())
	r.mail.set(func() { r.mail.at["fetch"] = func(string) error { <-hold; return nil } })
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	err = r.x.pool.with(ctx, b, func(s *session) error {
		if _, err := s.open("INBOX"); err != nil {
			return err
		}
		_, err := s.fetch(imap.SeqSetNum(1), rowOptions(), maxHeaders)
		return err
	})
	if err != tooSlow {
		t.Errorf("%v", err)
	}
}
