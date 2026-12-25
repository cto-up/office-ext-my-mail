package main

import (
	"bufio"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// sentMail is an email the outgoing server took.
type sentMail struct {
	From string
	To   []string
	Raw  string
}

// smtpServer is an outgoing mail server on this machine, over real TLS.
type smtpServer struct {
	t     testing.TB
	ports [2]int

	mu   sync.Mutex
	took []sentMail
	// say answers a command instead of the server; "drop" ends the connection.
	say map[string]string
	// at is called when a command comes, before its answer.
	at    map[string]func()
	noTLS bool
	auths string
	// accounts are the passwords, by address.
	accounts map[string]string
	// holder is the account a token opens.
	holder func(token string) string
	logins int
	// size is the largest email it says it takes, 0 for any.
	size int
}

func newSMTPServer(t testing.TB) *smtpServer {
	t.Helper()
	s := &smtpServer{t: t, say: map[string]string{}, at: map[string]func(){}, auths: "PLAIN LOGIN", accounts: map[string]string{}}
	secure := &tls.Config{Certificates: []tls.Certificate{certificateFor(t, smtpName, "smtp.office365.com", "smtp.gmail.com")}, MinVersion: tls.VersionTLS12}
	for i := range s.ports {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		must(t, err)
		s.ports[i] = ln.Addr().(*net.TCPAddr).Port
		t.Cleanup(func() { _ = ln.Close() })
		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				go func() {
					defer func() { _ = conn.Close() }()
					if i == 0 {
						conn = tls.Server(conn, secure)
					}
					s.serve(conn, secure, i == 0)
				}()
			}
		}()
	}
	return s
}

func (s *smtpServer) set(change func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	change()
}

func (s *smtpServer) sent() []sentMail {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]sentMail(nil), s.took...)
}

var errDropped = errors.New("dropped")

func (s *smtpServer) serve(conn net.Conn, secure *tls.Config, protected bool) {
	r := bufio.NewReader(conn)
	reply := func(step, line string) error {
		s.mu.Lock()
		at, said := s.at[step], s.say[step]
		s.mu.Unlock()
		if at != nil {
			at()
		}
		if said == "mute" {
			_, _ = io.Copy(io.Discard, conn) // until the service gives up
			return errDropped
		}
		if said == "drop" {
			return errDropped
		}
		if said != "" {
			line = said
		}
		_, err := fmt.Fprintf(conn, "%s\r\n", line)
		return errors.Join(err, map[bool]error{true: errRefused}[said != ""])
	}
	if reply("greeting", "220 ready") != nil {
		return
	}
	var m sentMail
	in := false
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		verb, rest, _ := strings.Cut(line, " ")
		switch strings.ToUpper(verb) {
		case "EHLO":
			s.mu.Lock()
			more := "250-8BITMIME\r\n250-SIZE " + strconv.Itoa(s.size) + "\r\n"
			if !protected && !s.noTLS {
				more += "250-STARTTLS\r\n"
			}
			if protected {
				more += "250-AUTH " + s.auths + "\r\n"
			}
			s.mu.Unlock()
			err = reply("hello", "250-"+smtpName+"\r\n"+more+"250 OK")
		case "STARTTLS":
			if err = reply("starttls", "220 go"); err == nil {
				conn = tls.Server(conn, secure)
				r, protected = bufio.NewReader(conn), true
			}
		case "AUTH":
			s.set(func() { s.logins++ })
			user, pass, token := "", "", ""
			if how, first, _ := strings.Cut(rest, " "); how == "PLAIN" {
				raw, _ := base64.StdEncoding.DecodeString(first)
				if p := strings.Split(string(raw), "\x00"); len(p) == 3 {
					user, pass = p[1], p[2]
				}
			} else if how == "XOAUTH2" {
				raw, _ := base64.StdEncoding.DecodeString(first)
				user, token = xoauth2Of(string(raw))
				s.mu.Lock()
				if s.holder != nil && s.holder(token) == user {
					pass = s.accounts[user]
				}
				s.mu.Unlock()
				if pass == "" {
					_, _ = fmt.Fprint(conn, "334 eyJzdGF0dXMiOiI0MDAifQ==\r\n")
					if got, _ := r.ReadString('\n'); got != "\r\n" {
						return
					}
				}
			} else {
				for _, to := range []*string{&user, &pass} {
					_, _ = fmt.Fprint(conn, "334 VXNlcm5hbWU6\r\n")
					got, _ := r.ReadString('\n')
					raw, _ := base64.StdEncoding.DecodeString(strings.TrimSpace(got))
					*to = string(raw)
				}
			}
			s.set(func() { in = pass != "" && s.accounts[user] == pass })
			if in {
				err = reply("login", "235 welcome")
			} else {
				err = reply("login", "535 no: "+user)
			}
		case "MAIL":
			m = sentMail{From: rest}
			err = reply("sender", "250 OK")
		case "RCPT":
			m.To = append(m.To, rest)
			err = reply("recipient", "250 OK")
		case "DATA":
			if !in {
				return
			}
			if err = reply("data", "354 go on"); err != nil {
				break
			}
			s.mu.Lock()
			cutShort := s.say["body"] == "drop"
			s.mu.Unlock()
			var b strings.Builder
			for {
				if cutShort && b.Len() > 0 {
					return
				}
				line, readErr := r.ReadString('\n')
				if readErr != nil {
					return
				}
				if line == ".\r\n" {
					break
				}
				b.WriteString(strings.TrimPrefix(line, "."))
			}
			m.Raw = b.String()
			s.mu.Lock()
			refused := strings.HasPrefix(s.say["end"], "4") || strings.HasPrefix(s.say["end"], "5")
			if !refused {
				s.took = append(s.took, m)
			}
			s.mu.Unlock()
			err = reply("end", "250 taken")
		case "QUIT":
			_, _ = fmt.Fprint(conn, "221 bye\r\n")
			return
		default:
			err = reply("other", "500 what")
		}
		if errors.Is(err, errDropped) {
			return
		}
	}
}

var errRefused = errors.New("refused")

func base64Lines(data []byte) string {
	raw := base64.StdEncoding.EncodeToString(data)
	var b strings.Builder
	b.Grow(len(raw) + len(raw)/38 + 2)
	for len(raw) > 76 {
		b.WriteString(raw[:76] + "\r\n")
		raw = raw[76:]
	}
	return b.String() + raw
}
