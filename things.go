package main

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	officeext "github.com/cto-up/office-ext-go"
	"github.com/emersion/go-imap/v2"
	gomail "github.com/emersion/go-message/mail"
)

// thingTime is less than the 2 seconds Office waits.
const thingTime = 1800 * time.Millisecond

// linked are the folders whose emails the search of Office finds.
var linked = []role{inbox, archive}

var errOtherMailbox = officeext.Problem{Field: "messages", Message: officeext.Text{
	"en": "This link is to an email of another mailbox, or of this one before it was connected again. Search for the email.",
	"fr": "Ce lien mène à un email d'une autre boîte, ou de celle-ci avant qu'elle soit reconnectée. Cherchez l'email.",
}}

// linkMark ends the id in a link: two mailboxes number their emails alike, and
// a link must never open another email for somebody else.
func (b box) linkMark() string { return "~" + digest("link " + b.connection)[:8] }

// unlinked reads the ids of links among ids.
func (b box) unlinked(ids string) (string, error) {
	all := strings.Fields(ids)
	for i, id := range all {
		if plain, mark, link := strings.Cut(id, "~"); link {
			if "~"+mark != b.linkMark() {
				return "", errOtherMailbox
			}
			all[i] = plain
		}
	}
	return strings.Join(all, " "), nil
}

func (x *service) things(answer func(context.Context, call, officeext.ThingQuery) ([]officeext.Thing, error)) does {
	return func(ctx context.Context, c call) (string, error) {
		return officeext.Things(func(ctx context.Context, _ officeext.Installation, _ officeext.Run, q officeext.ThingQuery) ([]officeext.Thing, error) {
			return answer(ctx, c, q)
		})(ctx, c.in, c.run)
	}
}

func thingOptions() *imap.FetchOptions {
	return &imap.FetchOptions{Flags: true, InternalDate: true, BodySection: []*imap.FetchItemBodySection{headers("Subject", "From", "Message-ID")}}
}

func (x *service) describeThings(ctx context.Context, c call, q officeext.ThingQuery) ([]officeext.Thing, error) {
	var places []place
	for _, id := range q.IDs {
		own, err := c.box.unlinked(id)
		if p, ok := placeOf(own); err == nil && own != id && ok && slices.Contains(linked, p.role) {
			places = append(places, p)
		}
	}
	if len(places) == 0 {
		return nil, nil
	}
	var all []officeext.Thing
	err := x.pool.with(ctx, c.box, func(s *session) error {
		all = nil
		for _, group := range byFolder(places) {
			err := s.at(group[0])
			if err == gone {
				continue
			}
			if err != nil {
				return err
			}
			emails, err := s.fetch(uidsOf(group), thingOptions(), maxHeaders)
			if err != nil {
				return err
			}
			for _, f := range emails {
				if !f.has(imap.FlagDeleted) {
					all = append(all, c.thing(group[0], f))
				}
			}
		}
		return nil
	})
	return all, err
}

// findThings looks for emails whose subject and sender hold every word. It
// never reads their text.
func (x *service) findThings(ctx context.Context, c call, q officeext.ThingQuery) ([]officeext.Thing, error) {
	text := plain(q.Text)
	if n := utf8.RuneCountInString(text); n > maxSearch {
		return nil, tooLong("text", n, maxSearch)
	}
	words := strings.Fields(text)
	if len(words) == 0 {
		return nil, nil
	}
	what := &imap.SearchCriteria{NotFlag: []imap.Flag{imap.FlagDeleted}}
	for _, w := range words {
		in := func(header string) imap.SearchCriteria {
			return imap.SearchCriteria{Header: []imap.SearchCriteriaHeaderField{{Key: header, Value: w}}}
		}
		what.Or = append(what.Or, [2]imap.SearchCriteria{in("Subject"), in("From")})
	}
	var all []officeext.Thing
	err := x.pool.with(ctx, c.box, func(s *session) error {
		all = nil
		known := map[string]bool{}
		for _, r := range linked {
			name, err := s.folder(r)
			if err != nil {
				return err
			}
			if name == "" {
				continue
			}
			at, err := s.open(name)
			if err != nil {
				return err
			}
			found, err := s.client.UIDSearch(what, nil).Wait()
			if err != nil {
				return err
			}
			uids := found.AllUIDs()
			if len(uids) == 0 {
				continue
			}
			slices.Sort(uids)
			emails, err := s.fetch(imap.UIDSetNum(uids[max(0, len(uids)-officeext.MaxThingsFound):]...), thingOptions(), maxHeaders)
			if err != nil {
				return err
			}
			for _, f := range emails {
				// At Google, what is in the inbox is in All Mail too.
				id := idIn(gomail.Header{Header: headOf(f.data[0])})
				if id == "" || !known[id] {
					all = append(all, c.thing(place{role: r, validity: at.UIDValidity}, f))
				}
				known[id] = true
			}
		}
		return nil
	})
	slices.SortStableFunc(all, func(a, b officeext.Thing) int { return b.Updated.Compare(a.Updated) })
	return all[:min(len(all), officeext.MaxThingsFound)], err
}

func (c call) thing(in place, f fetched) officeext.Thing {
	h := gomail.Header{Header: headOf(f.data[0])}
	in.uid = f.uid
	t := officeext.Thing{ID: in.String() + c.box.linkMark(), Updated: f.arrived.UTC(),
		Title: cmp.Or(cut(subjectOf(h), officeext.MaxThingTitle), c.say("(no subject)", "(sans objet)"))}
	if from := people(h, "From"); len(from) > 0 {
		t.Person = cut(cmp.Or(from[0].Name, from[0].Address), officeext.MaxThingPerson)
	}
	return t
}
