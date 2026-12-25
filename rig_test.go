//go:debug x509usefallbackroots=1

package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"math/big"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cto-up/core-lib/pkg/shared/config"
	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
	"github.com/emersion/go-sasl"
	"github.com/jackc/pgx/v5"
	"golang.org/x/net/dns/dnsmessage"

	officeext "github.com/cto-up/office-ext-go"
	"github.com/cto-up/office-ext-go/officeexttest"
)

const (
	benAddress = "ben@acme.test"
	anaAddress = "ana@acme.test"
	password   = "s3cret-Password"
	mailHost   = "mail.acme.test"
	smtpName   = "smtp.acme.test"
	testKey    = "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff" // gitleaks:allow
)

var ben, ana = officeexttest.Person("ben"), officeexttest.Person("ana")

// authority signs the certificates the tests trust, and only them.
var authority struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

func TestMain(m *testing.M) {
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "tests"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	if raw := os.Getenv("MYMAIL_TEST_AUTHORITY"); raw != "" {
		pool := x509.NewCertPool()
		pool.AppendCertsFromPEM([]byte(raw))
		x509.SetFallbackRoots(pool)
	} else {
		key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		der, _ := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
		authority.cert, _ = x509.ParseCertificate(der)
		authority.key = key
		pool := x509.NewCertPool()
		pool.AddCert(authority.cert)
		x509.SetFallbackRoots(pool)
	}
	namesLeadHere()
	allowPrivate(true)
	if port := os.Getenv("MYMAIL_TEST_SERVICE"); port != "" {
		os.Exit(serviceAlone(port))
	}
	os.Exit(m.Run())
}

func allowPrivate(yes bool) {
	c := config.Current()
	c.Network.AllowPrivateMailHosts = yes
	config.Set(c)
}

// namesLeadHere has every name of a mail server lead to this machine.
func namesLeadHere() {
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		panic(err)
	}
	go func() {
		buf := make([]byte, 1500)
		for {
			n, from, err := conn.ReadFrom(buf)
			if err != nil {
				return
			}
			var q dnsmessage.Message
			if q.Unpack(buf[:n]) != nil || len(q.Questions) == 0 {
				continue
			}
			a := dnsmessage.Message{Header: dnsmessage.Header{ID: q.ID, Response: true, RecursionAvailable: true}, Questions: q.Questions}
			if name := q.Questions[0].Name; q.Questions[0].Type == dnsmessage.TypeA {
				a.Answers = []dnsmessage.Resource{{
					Header: dnsmessage.ResourceHeader{Name: name, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET, TTL: 1},
					Body:   &dnsmessage.AResource{A: [4]byte{127, 0, 0, 1}},
				}}
			}
			raw, _ := a.Pack()
			_, _ = conn.WriteTo(raw, from)
		}
	}()
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "udp", conn.LocalAddr().String())
	}}
}

func certificateFor(t testing.TB, names ...string) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must(t, err)
	template := &x509.Certificate{SerialNumber: big.NewInt(2), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), DNSNames: names}
	der, err := x509.CreateCertificate(rand.Reader, template, authority.cert, &key.PublicKey, authority.key)
	must(t, err)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func freePort(t testing.TB) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	defer func() { _ = ln.Close() }()
	_, port, err := net.SplitHostPort(ln.Addr().String())
	must(t, err)
	return port
}

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// mailServer is an IMAP server on this machine, over real TLS.
type mailServer struct {
	puts  int
	t     testing.TB
	port  int
	mem   *imapmemserver.Server
	boxes map[string]*imapmemserver.User

	mu     sync.Mutex
	down   bool
	logins int
	open   int
	// holder is the account a token opens; without it, only passwords do.
	holder func(token string) string
	// at is called when a command comes, before it is done; an error of it is
	// the answer, and errDropped ends the connection.
	at map[string]func(folder string) error
}

func newMailServer(t testing.TB) *mailServer {
	t.Helper()
	s := &mailServer{t: t, mem: imapmemserver.New(), boxes: map[string]*imapmemserver.User{}, at: map[string]func(string) error{}}
	server := imapserver.New(&imapserver.Options{
		NewSession: func(c *imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.down {
				return nil, nil, errors.New("down")
			}
			s.open++
			return &gated{SessionIMAP4rev2: s.mem.NewSession().(imapserver.SessionIMAP4rev2), s: s, conn: c.NetConn()}, nil, nil
		},
		Caps:         imap.CapSet{imap.CapIMAP4rev1: {}, imap.CapUIDPlus: {}, imap.CapMove: {}},
		InsecureAuth: true, Logger: log.New(io.Discard, "", 0),
	})
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{certificateFor(t, mailHost, microsoft, gmail)}, MinVersion: tls.VersionTLS12})
	must(t, err)
	s.port = ln.Addr().(*net.TCPAddr).Port
	go func() { _ = server.Serve(ln) }()
	t.Cleanup(func() { _ = server.Close() })
	return s
}

type gated struct {
	imapserver.SessionIMAP4rev2
	s    *mailServer
	conn net.Conn
}

func (g *gated) pass(command, folder string) error {
	g.s.mu.Lock()
	at := g.s.at[command]
	g.s.mu.Unlock()
	if at == nil {
		return nil
	}
	err := at(folder)
	if errors.Is(err, errDropped) {
		_ = g.conn.Close()
	}
	return err
}

func (g *gated) Close() error {
	g.s.set(func() { g.s.open-- })
	return g.SessionIMAP4rev2.Close()
}

func (g *gated) Login(user, pass string) error {
	g.s.set(func() { g.s.logins++ })
	return errors.Join(g.pass("login", ""), g.SessionIMAP4rev2.Login(user, pass))
}

func (g *gated) AuthenticateMechanisms() []string { return []string{"XOAUTH2"} }

func (g *gated) Authenticate(mech string) (sasl.Server, error) {
	g.s.mu.Lock()
	defer g.s.mu.Unlock()
	if mech != "XOAUTH2" || g.s.holder == nil {
		return nil, errors.New("no such mechanism")
	}
	return &tokenLogin{g: g, holder: g.s.holder}, nil
}

type tokenLogin struct {
	g       *gated
	holder  func(string) string
	refused bool
}

func (l *tokenLogin) Next(response []byte) ([]byte, bool, error) {
	no := &imap.Error{Type: imap.StatusResponseTypeNo, Text: "AUTHENTICATE failed for " + benAddress}
	if l.refused {
		return nil, false, no
	}
	if response == nil {
		return nil, false, nil
	}
	if user, token := xoauth2Of(string(response)); user != "" && l.holder(token) == user {
		return nil, true, l.g.Login(user, password)
	}
	l.refused = true
	return []byte(`{"status":"400","schemes":"Bearer"}`), false, nil
}

func xoauth2Of(response string) (user, token string) {
	p := strings.Split(response, "\x01")
	if len(p) != 4 || p[2] != "" || p[3] != "" {
		return "", ""
	}
	user, ok := strings.CutPrefix(p[0], "user=")
	token, isBearer := strings.CutPrefix(p[1], "auth=Bearer ")
	if !ok || !isBearer {
		return "", ""
	}
	return user, token
}

func (g *gated) Fetch(w *imapserver.FetchWriter, set imap.NumSet, options *imap.FetchOptions) error {
	if err := g.pass("fetch", ""); err != nil {
		return err
	}
	return g.SessionIMAP4rev2.Fetch(w, set, options)
}

func (g *gated) Append(folder string, r imap.LiteralReader, options *imap.AppendOptions) (*imap.AppendData, error) {
	data, err := g.SessionIMAP4rev2.Append(folder, r, options)
	if err == nil {
		err = g.pass("append", folder)
	}
	return data, err
}

func (s *mailServer) account(address string) *imapmemserver.User {
	u := imapmemserver.NewUser(address, password)
	must(s.t, u.Create("INBOX", nil))
	s.mem.AddUser(u)
	s.boxes[address] = u
	return u
}

func (s *mailServer) set(change func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	change()
}

type literal struct{ *strings.Reader }

func (l literal) Size() int64 { return l.Reader.Size() }

func (s *mailServer) put(address, folder, raw string, flags ...imap.Flag) {
	s.t.Helper()
	s.puts++ // one second after another: IMAP counts in seconds
	_, err := s.boxes[address].Append(folder, literal{strings.NewReader(raw)}, &imap.AppendOptions{Time: time.Now().Add(time.Duration(s.puts)*time.Second - time.Hour), Flags: flags})
	must(s.t, err)
}

// letter is an email to write; zero values are left out or made up.
type letter struct {
	ID, From, To, Cc, Subject, Text, HTML, InReplyTo, References string
	Headers                                                      []string
	Files                                                        []attached
}

type attached struct {
	Name, Type, CID string
	Data            []byte
}

func (l letter) String() string {
	if l.From == "" {
		l.From = "Lea Martin <lea@client.example>"
	}
	if l.To == "" {
		l.To = benAddress
	}
	var b strings.Builder
	head := func(name, value string) {
		if value != "" {
			fmt.Fprintf(&b, "%s: %s\r\n", name, value)
		}
	}
	bracket := func(id string) string {
		if id == "" {
			return ""
		}
		return "<" + strings.ReplaceAll(id, " ", "> <") + ">"
	}
	head("From", l.From)
	head("To", l.To)
	head("Cc", l.Cc)
	head("Subject", l.Subject)
	head("Message-ID", bracket(l.ID))
	head("In-Reply-To", bracket(l.InReplyTo))
	head("References", bracket(l.References))
	head("Date", time.Now().Format(time.RFC1123Z))
	for _, h := range l.Headers {
		b.WriteString(h + "\r\n")
	}
	b.WriteString("Content-Type: multipart/mixed; boundary=bbb\r\n")
	if l.Text != "" || l.HTML == "" {
		b.WriteString("\r\n--bbb\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n" + l.Text)
	}
	if l.HTML != "" {
		b.WriteString("\r\n--bbb\r\nContent-Type: text/html; charset=utf-8\r\n\r\n" + l.HTML)
	}
	for _, f := range l.Files {
		fmt.Fprintf(&b, "\r\n--bbb\r\nContent-Type: %s\r\nContent-Transfer-Encoding: base64\r\n", f.Type)
		if f.CID != "" {
			fmt.Fprintf(&b, "Content-ID: <%s>\r\n", f.CID)
		} else {
			fmt.Fprintf(&b, "Content-Disposition: attachment; filename=%q\r\n", f.Name)
		}
		b.WriteString("\r\n" + base64Lines(f.Data))
	}
	b.WriteString("\r\n--bbb--\r\n")
	return b.String()
}

func openPostgres(t testing.TB) *officeext.PostgresStore {
	t.Helper()
	dsn := os.Getenv("OFFICE_EXT_TEST_DSN")
	if dsn == "" {
		t.Skip("OFFICE_EXT_TEST_DSN is not set")
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	must(t, err)
	defer func() { _ = conn.Close(ctx) }()
	_, err = conn.Exec(ctx, `DO $$ DECLARE r record; BEGIN
		FOR r IN SELECT tablename FROM pg_tables WHERE schemaname = current_schema() AND tablename LIKE 'ctoup\_mymail\_%' LOOP
			EXECUTE format('DROP TABLE %I CASCADE', r.tablename); END LOOP; END $$`)
	must(t, err)
	pg, err := officeext.OpenPostgres(ctx, officeext.PostgresConfig{URL: dsn, Key: testKey, Manifest: manifest, Migrations: migrations})
	must(t, err)
	t.Cleanup(pg.Close)
	return pg
}

// byHand has the tests start and stop the work of the service.
type byHand struct {
	*service
	all chan *officeext.Installations
}

func (b byHand) Work(ctx context.Context, all *officeext.Installations) error {
	b.all <- all
	<-ctx.Done()
	return nil
}

type rig struct {
	t      *testing.T
	mail   *mailServer
	smtp   *smtpServer
	office *officeexttest.Office
	in     *officeexttest.Installation
	x      *service
	pg     *officeext.PostgresStore
	all    *officeext.Installations
	logs   *syncBuffer
	stop   func()
}

type syncBuffer struct {
	mu sync.Mutex
	bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.Buffer.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.Buffer.String()
}

func settings(address string, change ...func(map[string]any)) map[string]any {
	s := map[string]any{"address": address, "password": password, "name": "", "imapHost": mailHost, "smtpHost": smtpName}
	for _, c := range change {
		c(s)
	}
	return s
}

// noNames is a resolver that knows no mail server.
type noNames struct{}

func (noNames) LookupMX(context.Context, string) ([]*net.MX, error) {
	return nil, errors.New("no such domain")
}

func (noNames) LookupSRV(context.Context, string, string, string) (string, []*net.SRV, error) {
	return "", nil, errors.New("no such domain")
}

// newRig is the service on Postgres, installed, with nobody connected and its
// work not started. It checks at the end that no word of an email was written
// in a table or in a log.
func newRig(t *testing.T, opts ...officeexttest.Option) *rig {
	t.Helper()
	r := &rig{t: t, pg: openPostgres(t), mail: newMailServer(t), smtp: newSMTPServer(t), logs: &syncBuffer{}, stop: func() {}}
	db, err := openStore(r.pg)
	must(t, err)
	logger := slog.New(slog.NewJSONHandler(r.logs, nil))
	r.x = newService(db, logger)
	r.x.imapPort, r.x.smtpPorts, r.x.names = r.mail.port, r.smtp.ports, noNames{}
	r.x.undo, r.x.retry, r.x.every = 0, time.Millisecond, 20*time.Millisecond
	hand := byHand{r.x, make(chan *officeext.Installations, 1)}
	r.office = officeexttest.New(t, hand, "extension.json", append(opts, officeexttest.WithStore(r.pg), officeexttest.WithLogger(logger))...)
	r.all = <-hand.all
	r.in = r.office.Install(nil)
	for _, address := range []string{benAddress, anaAddress} {
		r.mail.account(address)
		r.smtp.accounts[address] = password
	}
	t.Cleanup(func() {
		r.stop()
		r.x.pool.closeAll()
		r.noWordIsKept()
	})
	return r
}

// connected is newRig with Ben's mailbox.
func connected(t *testing.T) *rig {
	t.Helper()
	r := newRig(t)
	r.in.Connect(ben, settings(benAddress))
	return r
}

// work starts the service's own work, and stop ends it.
func (r *rig) work() {
	r.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = r.x.Work(ctx, r.all) }()
	r.stop = sync.OnceFunc(func() { cancel(); <-done })
}

type inputs map[string]any

func (r *rig) run(by officeexttest.Writer, key string, in inputs) *officeexttest.Run {
	r.t.Helper()
	if by.Kind == officeext.WriterAgent {
		return r.in.Run(by, nil, "ctoup_mymail_"+key, in)
	}
	return r.in.RunOnPage(by, "", "ctoup_mymail_"+key, in)
}

// ask is a command that must work, and into what its answer goes.
func (r *rig) ask(by officeexttest.Writer, key string, in inputs, into any) {
	r.t.Helper()
	run := r.run(by, key, in)
	if run.Status() != officeexttest.Done {
		r.t.Fatalf("%s %v: %s, %q\n%s", key, in, run.Status(), run.Sentence(), r.logs)
	}
	if into != nil {
		must(r.t, json.Unmarshal(run.Data(), into))
	}
}

// refuses is a command that must not work, for a reason that has these words.
func (r *rig) refuses(by officeexttest.Writer, key string, in inputs, words string) {
	r.t.Helper()
	run := r.run(by, key, in)
	if run.Status() != officeexttest.Failed || !strings.Contains(run.Sentence(), words) {
		r.t.Errorf("%s: %s, %q; want %q\n%s", key, run.Status(), run.Sentence(), words, r.logs)
	}
}

func (r *rig) listOf(by officeexttest.Writer, folder role) listed {
	r.t.Helper()
	var out listed
	r.ask(by, "list", inputs{"folder": string(folder)}, &out)
	return out
}

// first is the id of the newest email of a folder.
func (r *rig) first(by officeexttest.Writer, folder role) string {
	r.t.Helper()
	l := r.listOf(by, folder)
	if len(l.Conversations) == 0 {
		r.t.Fatalf("%s is empty\n%s", folder, r.logs)
	}
	return l.Conversations[0].Messages[0].ID
}

func (r *rig) opened(by officeexttest.Writer, in inputs) openAnswer {
	r.t.Helper()
	var out openAnswer
	r.ask(by, "open", in, &out)
	return out
}

func (r *rig) sql(q string, args ...any) {
	r.t.Helper()
	_, err := r.pg.Pool().Exec(r.t.Context(), sql(q), args...)
	must(r.t, err)
}

func (r *rig) number(q string, args ...any) int {
	r.t.Helper()
	var n int
	must(r.t, r.pg.Pool().QueryRow(r.t.Context(), sql(q), args...).Scan(&n))
	return n
}

// until waits for a condition, for as long as a slow machine needs.
func until(t testing.TB, what string, is func() bool) {
	t.Helper()
	end := time.Now().Add(30 * time.Second)
	for !is() {
		if time.Now().After(end) {
			t.Fatalf("not in time: %s", what)
		}
		<-time.After(5 * time.Millisecond)
	}
}

// secretWords are in the emails of the tests: no table and no log has them.
var secretWords = []string{"lea@client.example", "client.example", "Lea Martin", "Martin", "offer.pdf", benAddress, anaAddress, "@acme.test", password, "invoice", "msg-", "bientôt", "newsletter"}

func (r *rig) noWordIsKept() {
	if r.t.Failed() {
		for line := range strings.Lines(r.logs.String()) {
			if !strings.Contains(line, `"level":"INFO"`) {
				r.t.Log(line)
			}
		}
		rows, _ := r.pg.Pool().Query(context.Background(), sql(`SELECT concat_ws(' ', state, reason, attempts, lease, filed, next_at - now()) FROM {prefix}_sends`))
		sends, _ := pgx.CollectRows(rows, pgx.RowTo[string])
		r.t.Logf("the sendings: %q, %d emails left", sends, len(r.smtp.sent()))
		return
	}
	ctx := context.Background()
	rows, err := r.pg.Pool().Query(ctx, `SELECT tablename::text FROM pg_tables WHERE schemaname = current_schema() AND tablename LIKE 'ctoup\_mymail\_%'`)
	must(r.t, err)
	tables, err := pgx.CollectRows(rows, pgx.RowTo[string])
	must(r.t, err)
	for _, name := range []string{"mailboxes", "sends", "sent_days", "connections"} {
		if !slices.Contains(tables, "ctoup_mymail_"+name) {
			r.t.Errorf("no table %s in %v", name, tables)
		}
	}
	held := r.logs.String()
	for _, name := range tables {
		var all string
		must(r.t, r.pg.Pool().QueryRow(ctx, `SELECT COALESCE(string_agg(t::text, E'\n'), '') FROM `+name+` t`).Scan(&all))
		held += all
	}
	for _, w := range secretWords {
		if strings.Contains(strings.ToLower(held), strings.ToLower(w)) {
			r.t.Errorf("%q is in a table or in a log", w)
		}
	}
}
