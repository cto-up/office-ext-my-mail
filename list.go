package main

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/mail"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	officeext "github.com/cto-up/office-ext-go"
	"github.com/emersion/go-imap/v2"
	gomail "github.com/emersion/go-message/mail"
)

const (
	// maxListed are the emails of one answer; an AI agent gets fewer.
	maxListed   = 50
	maxSearch   = 200
	searchTime  = 25 * time.Second
	maxShown    = 5
	wordsLength = 200
)

// rowHeaders are what a list shows, and what puts an email in its conversation.
var rowHeaders = []string{"From", "To", "Cc", "Reply-To", "Subject", "Date", "Message-ID", "In-Reply-To", "References",
	"List-Unsubscribe", "List-Unsubscribe-Post", headDraft, headPrepared, headAnswers, headWritten}

func headers(fields ...string) *imap.FetchItemBodySection {
	return &imap.FetchItemBodySection{Specifier: imap.PartSpecifierHeader, HeaderFields: fields, Peek: true}
}

func rowOptions() *imap.FetchOptions {
	return &imap.FetchOptions{UID: true, Flags: true, InternalDate: true, RFC822Size: true, BodyStructure: &imap.FetchItemBodyStructure{Extended: true},
		BodySection: []*imap.FetchItemBodySection{headers(rowHeaders...)}}
}

// person is a name and an address, as an email gives them.
type person struct {
	Name    string `json:"name,omitempty"`
	Address string `json:"address"`
}

func persons(list []*mail.Address) []person {
	out := make([]person, len(list))
	for i, a := range list {
		out[i] = person{a.Name, a.Address}
	}
	return out
}

// conversation is one line of a list. What is under quoted, strangers wrote.
type conversation struct {
	ID         string    `json:"id"`
	At         time.Time `json:"at"`
	Messages   []row     `json:"messages"`
	Unread     bool      `json:"unread,omitempty"`
	Files      bool      `json:"files,omitempty"`
	Draft      string    `json:"draft,omitempty"`
	Version    int       `json:"version,omitempty"`
	PreparedBy string    `json:"preparedBy,omitempty"`
	Quoted     struct {
		People  []person `json:"people"`
		Subject string   `json:"subject"`
	} `json:"quoted"`
}

// row is one email of it, the newest first.
type row struct {
	ID       string    `json:"id"`
	At       time.Time `json:"at"`
	Unread   bool      `json:"unread,omitempty"`
	Answered bool      `json:"answered,omitempty"`
}

// sendingState is what became of an email a person asked to send.
type sendingState struct {
	Draft string `json:"draft"`
	State string `json:"state"`
	// Reason is a code, for what was not sent.
	Reason string `json:"reason,omitempty"`
	// Recipient is which one was refused, from 1, in the order to, cc, bcc.
	Recipient int `json:"recipient,omitempty"`
	// UndoFor is how many milliseconds are left to take it back.
	UndoFor int64     `json:"undoFor,omitempty"`
	At      time.Time `json:"at"`
}

type listed struct {
	Folder        role           `json:"folder"`
	Conversations []conversation `json:"conversations"`
	// After asks for the next ones; "" when there are none.
	After    string         `json:"after,omitempty"`
	Unread   int            `json:"unread"`
	Drafts   int            `json:"drafts"`
	Sendings []sendingState `json:"sendings,omitempty"`
}

func digest(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:10])
}

// rootOf is the first email of the conversation one is in.
func rootOf(h gomail.Header) string {
	if ids := idsIn(h, "References"); len(ids) > 0 {
		return ids[0]
	}
	if ids := idsIn(h, "In-Reply-To"); len(ids) > 0 {
		return ids[0]
	}
	return idIn(h)
}

func conversations(r role, validity uint32, emails []fetched) []conversation {
	out := []conversation{}
	at := map[string]int{}
	for _, f := range emails {
		if f.has(imap.FlagDeleted) {
			continue
		}
		head := headOf(f.data[0])
		h := gomail.Header{Header: head}
		id := place{r, validity, f.uid}.String()
		one := row{ID: id, At: f.arrived.UTC(), Unread: r != sent && r != drafts && !f.has(imap.FlagSeen), Answered: f.has(imap.FlagAnswered)}
		root := digest(cmp.Or(rootOf(h), id))
		who := people(h, "From")
		if r == sent || r == drafts {
			who = slices.Concat(people(h, "To"), people(h, "Cc"))
		}
		i, known := at[root]
		if !known || r == drafts {
			i = len(out)
			at[root] = i
			c := conversation{ID: root, At: one.At}
			c.Quoted.Subject = cut(subjectOf(h), wordsLength)
			c.Quoted.People = []person{}
			if r == drafts {
				c.Draft, c.Version, _ = markOf(head)
				prepared, _ := head.Text(headPrepared)
				c.PreparedBy = oneLine(prepared, maxName)
			}
			out = append(out, c)
		}
		c := &out[i]
		c.Messages = append(c.Messages, one)
		c.Unread = c.Unread || one.Unread
		c.Files = c.Files || len(filesOf(f.structure)) > 0
		for _, p := range persons(who) {
			if len(c.Quoted.People) < maxShown && !slices.ContainsFunc(c.Quoted.People, func(o person) bool { return strings.EqualFold(o.Address, p.Address) }) {
				c.Quoted.People = append(c.Quoted.People, p)
			}
		}
	}
	return out
}

var (
	afterRe       = regexp.MustCompile(`^([0-9]{1,10})\.([0-9]{1,10})$`)
	errListIsAway = officeext.Problem{Field: "after", Message: officeext.Text{
		"en": "This folder was made again by the mail server. Read the list from the start.",
		"fr": "Ce dossier a été refait par le serveur de messagerie. Relisez la liste depuis le début.",
	}}
)

// afterOf reads where the next ones start, for the folder as it is now.
func afterOf(after string, validity uint32) (uint32, error) {
	if after == "" {
		return 0, nil
	}
	m := afterRe.FindStringSubmatch(after)
	if m == nil {
		return 0, errListIsAway
	}
	v, err1 := strconv.ParseUint(m[1], 10, 32)
	n, err2 := strconv.ParseUint(m[2], 10, 32)
	if err1 != nil || err2 != nil || uint32(v) != validity || n == 0 {
		return 0, errListIsAway
	}
	return uint32(n), nil
}

func (c call) mostListed() int {
	if c.agent() {
		return maxListed / 2
	}
	return maxListed
}

func (x *service) list(ctx context.Context, c call) (string, error) {
	var in struct{ Folder, After string }
	if err := c.input(&in); err != nil {
		return "", err
	}
	r, err := roleOf(in.Folder)
	if err != nil {
		return "", err
	}
	out := listed{Folder: r}
	var emails []fetched
	var validity, first uint32
	err = x.pool.with(ctx, c.box, func(s *session) error {
		emails, first = nil, 0
		if err := s.counts(&out); err != nil {
			return err
		}
		name, err := s.folder(r)
		if err != nil || name == "" {
			return err
		}
		at, err := s.open(name)
		if err != nil {
			return err
		}
		validity = at.UIDValidity
		before, err := afterOf(in.After, validity)
		if err != nil {
			return err
		}
		// A place in the folder, not an email's own number: what was deleted
		// below only shows some twice, and never hides one.
		last := at.NumMessages
		if before > 0 {
			last = min(last, before-1)
		}
		if last == 0 {
			return nil
		}
		first = 1
		if most := uint32(c.mostListed()); last > most {
			first = last - most + 1
		}
		var set imap.SeqSet
		set.AddRange(first, last)
		emails, err = s.fetch(set, rowOptions(), maxHeaders)
		return err
	})
	if err != nil {
		return "", err
	}
	slices.SortFunc(emails, func(a, b fetched) int { return cmp.Compare(b.seq, a.seq) })
	if out.Sendings, err = x.sendingsOf(ctx, c.box.key); err != nil {
		return "", err
	}
	err = c.giveRows(&out, validity, emails, func(n int) uint32 {
		if n < len(emails) {
			return emails[n-1].seq
		}
		if first > 1 {
			return first
		}
		return 0
	})
	if err != nil {
		return "", err
	}
	return c.howMany(len(out.Conversations)), nil
}

// giveRows gives as many as the answer takes. after is where to go on once n of
// them are given.
func (c call) giveRows(out *listed, validity uint32, emails []fetched, after func(n int) uint32) error {
	for n := len(emails); ; n /= 2 {
		out.Conversations, out.After = conversations(out.Folder, validity, emails[:n]), ""
		if n > 0 || len(emails) == 0 {
			if next := after(n); next > 0 {
				out.After = fmt.Sprintf("%d.%d", validity, next)
			}
		}
		err := c.run.SetData(out)
		if n == 0 || !errors.Is(err, officeext.ErrDataTooLarge) {
			return err
		}
	}
}

func (c call) howMany(n int) string {
	switch n {
	case 0:
		return c.say("There is no email here.", "Il n'y a pas d'email ici.")
	case 1:
		return c.say("1 conversation.", "1 conversation.")
	}
	return fmt.Sprintf("%d conversations.", n)
}

// counts are asked together, before a folder is opened.
func (s *session) counts(out *listed) error {
	unread := s.client.Status("INBOX", &imap.StatusOptions{NumUnseen: true})
	if err := s.lookAtFolders(); err != nil {
		return err
	}
	at, err := unread.Wait()
	if err != nil {
		return err
	}
	if at.NumUnseen != nil {
		out.Unread = int(*at.NumUnseen)
	}
	if name := s.folders[drafts]; name != "" {
		at, err := s.client.Status(name, &imap.StatusOptions{NumMessages: true}).Wait()
		if err != nil {
			return err
		}
		if at.NumMessages != nil {
			out.Drafts = int(*at.NumMessages)
		}
	}
	return nil
}

func (x *service) sendingsOf(ctx context.Context, k key) ([]sendingState, error) {
	all, err := x.db.sendings(ctx, k)
	if err != nil {
		return nil, err
	}
	var out []sendingState
	for _, r := range all {
		s := sendingState{Draft: r.Draft, State: r.State, Reason: r.Reason, Recipient: r.Recipient, At: r.Asked.UTC()}
		if r.Ended != nil {
			s.At = r.Ended.UTC()
		}
		switch r.State {
		case stateWaiting, stateOpening:
			s.State = stateWaiting
			s.UndoFor = max(time.Until(r.Asked.Add(x.undo)).Milliseconds(), 0)
		}
		out = append(out, s)
	}
	return out, nil
}

func (x *service) search(ctx context.Context, c call) (string, error) {
	var in struct{ Text, Folder, After string }
	if err := c.input(&in); err != nil {
		return "", err
	}
	text := strings.TrimSpace(plain(in.Text))
	if n := utf8.RuneCountInString(text); n > maxSearch {
		return "", tooLong("text", n, maxSearch)
	}
	if text == "" || strings.ContainsAny(text, "\n") {
		return "", problem("text", "Type what to look for, on one line.", "Tapez ce que vous cherchez, sur une seule ligne.")
	}
	r, err := roleOf(in.Folder)
	if err != nil {
		return "", err
	}
	out := listed{Folder: r}
	var emails []fetched
	var validity uint32
	var uids []imap.UID
	err = x.pool.with(ctx, c.box, func(s *session) error {
		emails, uids = nil, nil
		if err := s.counts(&out); err != nil {
			return err
		}
		name, err := s.folder(r)
		if err != nil || name == "" {
			return err
		}
		at, err := s.open(name)
		if err != nil {
			return err
		}
		validity = at.UIDValidity
		before, err := afterOf(in.After, validity)
		if err != nil {
			return err
		}
		what := &imap.SearchCriteria{Text: []string{text}, NotFlag: []imap.Flag{imap.FlagDeleted}}
		if before > 1 {
			var older imap.UIDSet
			older.AddRange(1, imap.UID(before-1))
			what.UID = []imap.UIDSet{older}
		}
		found, err := s.client.UIDSearch(what, nil).Wait()
		if err != nil {
			return err
		}
		uids = found.AllUIDs()
		slices.Sort(uids)
		slices.Reverse(uids)
		if len(uids) == 0 {
			return nil
		}
		emails, err = s.fetch(imap.UIDSetNum(uids[:min(len(uids), c.mostListed())]...), rowOptions(), maxHeaders)
		return err
	})
	if err != nil {
		return "", err
	}
	slices.SortFunc(emails, func(a, b fetched) int { return cmp.Compare(b.uid, a.uid) })
	err = c.giveRows(&out, validity, emails, func(n int) uint32 {
		if n < len(emails) || len(uids) > c.mostListed() {
			return uint32(emails[n-1].uid)
		}
		return 0
	})
	if err != nil {
		return "", err
	}
	return c.howMany(len(out.Conversations)), nil
}
