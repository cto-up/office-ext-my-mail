package main

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/cto-up/core-lib/pkg/shared/mailer/mailread"

	officeext "github.com/cto-up/office-ext-go"
)

// serviceAlone is the service in a process of its own, for its memory to be
// that of its container.
func serviceAlone(ports string) int {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer stop()
	cfg, err := officeext.ConfigFromEnv(ctx, manifest, migrations...)
	if err == nil {
		log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
		cfg.Logger = log
		var db *store
		if db, err = openStore(cfg.Store); err == nil {
			x := newService(db, log)
			_, err = fmt.Sscan(ports, &x.imapPort, &x.smtpPorts[0], &x.smtpPorts[1])
			if err == nil {
				err = officeext.Serve(ctx, cfg, alone{x})
			}
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

// alone also reads the largest emails while others leave.
type alone struct{ *service }

func (a alone) Work(ctx context.Context, all *officeext.Installations) error {
	go a.readAll(ctx, all)
	return a.service.Work(ctx, all)
}

func (a alone) readAll(ctx context.Context, all *officeext.Installations) {
	list, _ := all.List(ctx)
	for _, in := range list {
		mine, _ := all.Connections(ctx, in)
		for _, c := range mine {
			go func() {
				for ctx.Err() == nil {
					input, _ := json.Marshal(map[string]string{"messages": "i.1.1 i.1.2 i.1.3 i.1.4", "message": "i.1.2", "file": "2"})
					run := officeext.Run{Input: input, Connection: c, By: officeext.Writer{ID: "ben", Kind: officeext.WriterPerson}}
					_, err := a.Commands()["ctoup_mymail_open"](ctx, in, run)
					if err != nil && ctx.Err() == nil {
						a.log.Error("an email was not opened", "error", err)
					}
				}
			}()
		}
	}
}

// containerMemory is that of compose.yml.
const containerMemory = 256 << 20

func TestMemoryStaysUnderTheContainers_Integration(t *testing.T) {
	const people = 6
	pg := openPostgres(t)
	db, err := openStore(pg)
	must(t, err)
	mail, smtp := newMailServer(t), newSMTPServer(t)
	office := httptest.NewServer(http.HandlerFunc(anOfficeThatForgets))
	t.Cleanup(office.Close)

	id := "00000000-0000-4000-8000-000000000000"
	must(t, pg.Save(t.Context(), officeext.Record{ID: id, Version: "1.0.0", OfficeURL: office.URL, Key: "key", SigningSecret: "secret"}))
	must(t, pg.SaveSettings(t.Context(), id, "1.0.0", json.RawMessage(`{}`)))
	inTheInbox := heavyLetters()
	for i := range people {
		address := fmt.Sprintf("p%d@acme.test", i)
		raw, _ := json.Marshal(settings(address))
		mail.account(address)
		smtp.set(func() { smtp.accounts[address] = password })
		c := officeext.Connection{ID: fmt.Sprintf("00000000-0000-4000-8000-%012d", i+1), Settings: raw}
		k := key{id, c.ID}
		must(t, db.connect(t.Context(), k, servers{mailHost, smtpName}))
		must(t, pg.SaveConnection(t.Context(), id, c))
		must(t, mail.boxes[address].Create("Drafts", nil))
		for _, l := range inTheInbox {
			mail.put(address, "INBOX", l)
		}
		a, err := readAccount(raw)
		must(t, err)
		d := draft{ID: strings.Repeat(string(rune('A'+i)), 26), Version: 1, Save: "A", Text: "Hello", Files: []mailread.Part{{Name: "a.pdf", ContentType: "application/pdf", Data: pdf(18 << 20)}}}
		d.To, _ = recipients("to", "lea@client.example")
		var b strings.Builder
		must(t, d.writer(a, time.Now())(&b))
		mail.put(address, "Drafts", b.String())
		_, err = db.ask(t.Context(), k, d.ID, sealed(raw, []byte(b.String())), false, 0)
		must(t, err)
	}
	runtime.GC()

	logs := &syncBuffer{}
	service := exec.CommandContext(t.Context(), os.Args[0])
	service.Stderr = logs
	service.Env = append(os.Environ(),
		fmt.Sprintf("MYMAIL_TEST_SERVICE=%d %d %d", mail.port, smtp.ports[0], smtp.ports[1]),
		"MYMAIL_TEST_AUTHORITY="+string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: authority.cert.Raw})),
		"OFFICE_EXT_DEV=1", "OFFICE_URL="+office.URL, "PORT="+freePort(t), "DATABASE_URL="+os.Getenv("OFFICE_EXT_TEST_DSN"), "ENCRYPTION_KEY="+testKey,
		// As in the Dockerfile.
		"GOMEMLIMIT=140MiB",
	)
	must(t, service.Start())
	until(t, "every email left and is in Sent", func() bool {
		var n int
		must(t, pg.Pool().QueryRow(t.Context(), sql(`SELECT count(*) FROM {prefix}_sends WHERE state = 'sent' AND filed`)).Scan(&n))
		return n == people
	})
	most := int64(0)
	if runtime.GOOS == "linux" {
		most = peakOnLinux(t, service.Process.Pid)
	}
	must(t, service.Process.Signal(syscall.SIGTERM))
	if err := service.Wait(); err != nil {
		t.Fatalf("the service: %v\n%s", err, logs)
	}
	if runtime.GOOS != "linux" {
		most = service.ProcessState.SysUsage().(*syscall.Rusage).Maxrss
	}
	if strings.Contains(logs.String(), "not opened") {
		t.Errorf("%s", logs)
	}
	t.Logf("the most memory held: %d MiB, with %d emails of 25 MB leaving while %d people read", most>>20, people, people)
	if most >= containerMemory {
		t.Errorf("%d MiB; the container has %d", most>>20, containerMemory>>20)
	}
}

// peakOnLinux is the most memory a running process held. Linux's Maxrss is not
// that: it starts from the peak of the process that started it.
func peakOnLinux(t *testing.T, pid int) int64 {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	must(t, err)
	for line := range strings.Lines(string(raw)) {
		if f := strings.Fields(line); len(f) == 3 && f[0] == "VmHWM:" {
			kib, err := strconv.ParseInt(f[1], 10, 64)
			must(t, err)
			return kib << 10
		}
	}
	t.Fatal("no VmHWM in the status of the service")
	return 0
}

// heavyLetters are emails whose texts are as large as what is read of one.
func heavyLetters() []string {
	file := []attached{{Name: "a.pdf", Type: "application/pdf", Data: pdf(1 << 20)}}
	return []string{
		letter{ID: "msg-1", HTML: strings.Repeat("<p>Hello &amp; <b>thank you</b></p>", 60_000)}.String(),
		letter{ID: "msg-2", Text: strings.Repeat("Hello, and thank you\r\n", 60_000), Files: file}.String(),
		letter{ID: "msg-3", HTML: strings.Repeat(`<a href="https://client.example/a">x</a>`, 40_000)}.String(),
		letter{ID: "msg-4", HTML: "<table>" + strings.Repeat("<tr><td>x", 200_000)}.String(),
	}
}

func pdf(size int) []byte { return []byte("%PDF-1.7\n" + strings.Repeat("a", size-9)) }

func anOfficeThatForgets(w http.ResponseWriter, r *http.Request) {
	_, _ = io.Copy(io.Discard, r.Body)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": map[string]any{"structuredContent": map[string]any{"told": true}}})
}
