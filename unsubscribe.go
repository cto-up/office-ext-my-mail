package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/mail"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-message"

	"crypto/rand"
)

// stop is how an email says to unsubscribe (RFC 2369, RFC 8058).
type stop struct {
	oneClick string
	email    *url.URL
}

func (s stop) kind() string {
	switch {
	case s.oneClick != "":
		return "one-click"
	case s.email != nil:
		return "email"
	}
	return ""
}

var angled = regexp.MustCompile(`<([^<>]+)>`)

// howToStop takes the one-click kind, on https and its usual port, or an email.
// A page to open is for the person, not for us.
func howToStop(head message.Header) stop {
	var s stop
	oneClick := strings.EqualFold(strings.TrimSpace(head.Get("List-Unsubscribe-Post")), "List-Unsubscribe=One-Click")
	for _, m := range angled.FindAllStringSubmatch(head.Get("List-Unsubscribe"), 10) {
		raw := strings.Join(strings.Fields(m[1]), "")
		u, err := url.Parse(raw)
		if err != nil {
			continue
		}
		switch strings.ToLower(u.Scheme) {
		case "https":
			if to, ok := safeLink(raw); ok && oneClick && s.oneClick == "" && (u.Port() == "" || u.Port() == "443") {
				s.oneClick = to
			}
		case "mailto":
			if to, err := url.PathUnescape(u.Opaque); err == nil && s.email == nil && addressRe.MatchString(to) {
				s.email = u
			}
		}
	}
	return s
}

var errNotAsked = problem("", "It did not take the request. Try again later, or delete its emails as they come.",
	"La demande n'a pas été prise. Réessayez plus tard, ou supprimez ses emails quand ils arrivent.")

func (x *service) unsubscribe(ctx context.Context, c call) (string, error) {
	var in struct{ Message string }
	if err := c.input(&in); err != nil {
		return "", err
	}
	ids, err := placesOf(in.Message, 1)
	if err != nil {
		return "", err
	}
	var how stop
	err = x.pool.with(ctx, c.box, func(s *session) error {
		if err := s.at(ids[0]); err != nil {
			return err
		}
		found, err := s.fetch(uidsOf(ids), &imap.FetchOptions{BodySection: []*imap.FetchItemBodySection{headers("List-Unsubscribe", "List-Unsubscribe-Post")}}, maxHeaders)
		if err == nil && len(found) == 0 {
			err = gone
		}
		if err != nil {
			return err
		}
		how = howToStop(headOf(found[0].data[0]))
		return nil
	})
	if err != nil {
		return "", err
	}
	asked := c.say("Asked to stop. It can take a few days.", "Demande d'arrêt envoyée. Cela peut prendre quelques jours.")
	switch {
	case how.oneClick != "":
		if !x.oneClick(ctx, how.oneClick) {
			return "", errNotAsked
		}
		return asked, nil
	case how.email != nil:
		return asked, x.askByEmail(ctx, c, how.email)
	}
	return "", problem("message", "This email does not say how to unsubscribe in one step.", "Cet email ne dit pas comment se désabonner en une étape.")
}

// oneClick follows no redirect: RFC 8058 has none, and the address was checked.
func (x *service) oneClick(ctx context.Context, address string) bool {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, address, strings.NewReader("List-Unsubscribe=One-Click"))
	if err != nil {
		return false
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", "Mozilla/5.0")
	web := *x.web
	web.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res, err := web.Do(req)
	if err != nil {
		return false
	}
	defer func() { _ = res.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 64<<10))
	return res.StatusCode/100 == 2
}

// askByEmail sends the email the newsletter asks for, one of the day's.
func (x *service) askByEmail(ctx context.Context, c call, to *url.URL) error {
	address, _ := url.PathUnescape(to.Opaque)
	what := to.Query()
	d := draft{ID: rand.Text(), Version: 1, Save: "A", To: []*mail.Address{{Address: address}},
		Subject: oneLine(what.Get("subject"), 200), Text: cut(clean(what.Get("body")), 1000)}
	if d.Subject == "" {
		d.Subject = "unsubscribe"
	}
	var raw strings.Builder
	if err := d.writer(c.box.account, time.Now())(&raw); err != nil {
		return err
	}
	write, size, err := leaving([]byte(raw.String()), time.Now(), false)
	if err != nil {
		return err
	}
	out, err := x.openSMTP(ctx, c.box)
	if err != nil {
		return errNotAsked
	}
	defer out.close()
	if out.address(c.box.account.Address, []string{address}, size) != nil {
		return errNotAsked
	}
	if err := count(ctx, x.db.pool, c.box.key); errors.Is(err, errDayFull) {
		return problem("", "You sent 200 emails today, the most for one day. Unsubscribe tomorrow.", "Vous avez envoyé 200 emails aujourd'hui, le maximum pour un jour. Désabonnez-vous demain.")
	} else if err != nil {
		return err
	}
	if err := out.give(write); err != nil && !errors.Is(err, errUnsure) {
		if err := x.db.uncount(ctx, c.box.key); err != nil {
			return err
		}
		return errNotAsked
	}
	return nil
}
