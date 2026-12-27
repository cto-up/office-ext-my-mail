package main

import (
	"cmp"
	"context"
	"crypto/rand"
	"fmt"
	"net/mail"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/cto-up/core-lib/pkg/shared/mailer/mailread"
	"github.com/emersion/go-imap/v2"
	gomail "github.com/emersion/go-message/mail"
)

const (
	// maxDrafts is how many of the last drafts one is looked for in.
	maxDrafts = 500
	// maxTyped is a list of recipients as it is typed.
	maxTyped = 10_000
)

var errDraftGone = problem("draft", "This draft is no longer in your mailbox. Copy your text, then start a new one.",
	"Ce brouillon n'est plus dans votre boîte. Copiez votre texte, puis commencez-en un nouveau.")

var errDraftLeaving = problem("draft", "This email is being sent, or was. Undo it first if there is time.",
	"Cet email est en train de partir, ou est parti. Annulez-le d'abord s'il est encore temps.")

// kept is a draft as the mailbox has it: the last copy of it, and all copies.
type kept struct {
	place
	size    int64
	version int
	save    string
	copies  imap.UIDSet
}

// findDraft opens the folder and looks at the last drafts. It does not ask the
// server to search: some answer from an index that is late.
func (s *session) findDraft(id string) (kept, bool, error) {
	var k kept
	name, err := s.folder(drafts)
	if err != nil || name == "" {
		return k, false, err
	}
	at, err := s.open(name)
	if err != nil || at.NumMessages == 0 {
		return k, false, err
	}
	var set imap.SeqSet
	set.AddRange(uint32(max(int64(at.NumMessages)-maxDrafts+1, 1)), at.NumMessages)
	all, err := s.fetch(set, &imap.FetchOptions{Flags: true, RFC822Size: true, BodySection: []*imap.FetchItemBodySection{headers(headDraft)}}, 1<<10)
	if err != nil {
		return k, false, err
	}
	for _, f := range all {
		mark, version, save := markOf(headOf(f.data[0]))
		if mark != id || f.has(imap.FlagDeleted) {
			continue
		}
		k.copies.AddNum(f.uid)
		if k.uid == 0 || version > k.version || version == k.version && f.uid > k.uid {
			k.place, k.size, k.version, k.save = place{drafts, at.UIDValidity, f.uid}, f.size, version, save
		}
	}
	return k, k.uid != 0, nil
}

// places reads the ids of emails, and those of drafts.
func (x *service) places(ctx context.Context, c call, ids string, most int) ([]place, error) {
	ids, err := c.box.unlinked(ids)
	if err != nil {
		return nil, err
	}
	var of []string
	for id := range strings.FieldsSeq(ids) {
		if draftRe.MatchString(id) && !slices.Contains(of, id) {
			of = append(of, id)
		}
	}
	if len(of) == 0 {
		return placesOf(ids, most)
	}
	if n := len(strings.Fields(ids)); n > most {
		return nil, tooMany(n, most)
	}
	where := map[string]string{}
	err = x.pool.with(ctx, c.box, func(s *session) error {
		for _, id := range of {
			k, ok, err := s.findDraft(id)
			if err != nil {
				return err
			}
			if !ok {
				return errDraftGone
			}
			where[id] = k.String()
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	var all []string
	for id := range strings.FieldsSeq(ids) {
		all = append(all, cmp.Or(where[id], id))
	}
	return placesOf(strings.Join(all, " "), most)
}

// saved is what a page keeps of a draft: the version it writes on next.
type saved struct {
	Draft   string `json:"draft"`
	Version int    `json:"version"`
	Quoted  struct {
		To    []person `json:"to"`
		Cc    []person `json:"cc,omitempty"`
		Files []file   `json:"files,omitempty"`
	} `json:"quoted"`
	Subject string `json:"subject"`
	Size    int64  `json:"size"`
}

// change writes a draft again, whole: a mailbox changes no email. The new copy
// is there before the old one goes, so that nothing typed is lost.
func (x *service) change(ctx context.Context, c call, id string, version int, room int64, edit func(s *session, d *draft) error) (saved, error) {
	unlock, err := x.lock(ctx, c.box.key)
	if err != nil {
		return saved{}, err
	}
	defer unlock()
	if row, ok, err := x.db.sending(ctx, c.box.key, id); err != nil {
		return saved{}, err
	} else if ok && row.State != stateFailed {
		return saved{}, errDraftLeaving
	}
	isNew := id == ""
	save, fresh, at := rand.Text()[:8], rand.Text(), time.Now()
	var out saved
	err = x.pool.with(ctx, c.box, func(s *session) error {
		var d draft
		var was kept
		var err error
		if !isNew {
			if was, d, err = x.loadDraft(ctx, c, s, id, version, save); err != nil {
				return err
			}
		}
		if d.Save == save {
			// Done already: the connection broke right after.
			out = d.saved(was.size)
			return s.remove(others(was.copies, was.uid))
		}
		release, err := x.hold(ctx, max(was.size*3, room))
		if err != nil {
			return err
		}
		defer release()
		if d.ID == "" {
			d.ID = fresh
		}
		if err := edit(s, &d); err != nil {
			return err
		}
		if c.agent() {
			d.Prepared = cmp.Or(oneLine(c.run.AgentName, maxName), "AI")
		} else {
			d.Prepared = ""
		}
		if err := d.check(); err != nil {
			return err
		}
		d.Version, d.Save = d.Version+1, save
		write := d.writer(c.box.account, at)
		size, err := sizeOf(write)
		if err != nil {
			return err
		}
		if size > maxEmail {
			return tooLarge(size)
		}
		folder, err := s.needFolder(drafts)
		if err != nil {
			return err
		}
		if _, err := s.append(folder, size, []imap.Flag{imap.FlagDraft, imap.FlagSeen}, at, write); err != nil {
			return err
		}
		out = d.saved(size)
		if was.uid == 0 {
			return nil
		}
		if err := s.at(was.place); err != nil {
			return err
		}
		return s.remove(was.copies)
	})
	return out, err
}

func others(all imap.UIDSet, but imap.UID) imap.UIDSet {
	uids, _ := all.Nums()
	return imap.UIDSetNum(slices.DeleteFunc(uids, func(u imap.UID) bool { return u == but })...)
}

// loadDraft reads a draft to change it, one of another mail program too.
func (x *service) loadDraft(ctx context.Context, c call, s *session, id string, version int, save string) (was kept, d draft, err error) {
	if p, foreign := placeOf(id); foreign {
		if p.role != drafts {
			return was, d, errDraftGone
		}
		if err := s.at(p); err != nil {
			return was, d, err
		}
		found, err := s.fetch(imap.UIDSetNum(p.uid), &imap.FetchOptions{RFC822Size: true, BodySection: []*imap.FetchItemBodySection{headers(headDraft)}}, maxHeaders)
		if err != nil {
			return was, d, err
		}
		if len(found) == 0 {
			return was, d, errDraftGone
		}
		if mark, _, _ := markOf(headOf(found[0].data[0])); mark != "" {
			return was, d, problem("draft", "Name this draft by its draft, not by its id.", "Nommez ce brouillon par son draft, pas par son id.")
		}
		was = kept{place: p, size: found[0].size, copies: imap.UIDSetNum(p.uid)}
	} else {
		var ok bool
		if was, ok, err = s.findDraft(id); err != nil {
			return was, d, err
		}
		if !ok {
			return was, d, errDraftGone
		}
		if was.version != version && was.save != save {
			return was, d, problem("version", "This draft was changed elsewhere since you opened it. Open it again: what you typed is not saved.",
				"Ce brouillon a été modifié ailleurs depuis que vous l'avez ouvert. Rouvrez-le : ce que vous avez tapé n'est pas enregistré.")
		}
	}
	if was.size > maxEmail+maxEmail/50 {
		return was, d, tooLarge(was.size)
	}
	release, err := x.hold(ctx, was.size*3)
	if err != nil {
		return was, d, err
	}
	defer release()
	s.allow(was.size)
	raw, err := s.one(was.uid, &imap.FetchItemBodySection{}, was.size+1)
	if err != nil {
		return was, d, err
	}
	d = readDraft(raw)
	if c.agent() && d.Prepared == "" {
		return was, d, problem("draft", "The person wrote this draft: an AI agent changes only drafts an AI agent wrote. Make a new one.",
			"La personne a écrit ce brouillon : un agent IA ne modifie que ceux d'un agent IA. Faites-en un nouveau.")
	}
	return was, d, nil
}

func (d draft) saved(size int64) saved {
	s := saved{Draft: d.ID, Version: d.Version, Subject: d.Subject, Size: size}
	s.Quoted.To, s.Quoted.Cc, s.Quoted.Files = persons(d.To), persons(d.Cc), d.files()
	return s
}

// files are numbered as open numbers them: the text is the first part.
func (d draft) files() []file {
	var out []file
	for i, f := range d.Files {
		out = append(out, file{fmt.Sprint(i + 2), f.Name, f.ContentType, int64(len(f.Data))})
	}
	return out
}

func (x *service) saveDraft(ctx context.Context, c call) (string, error) {
	var in struct {
		Draft, Answers             string
		To, Cc, Bcc, Subject, Text *string
		Version                    int
	}
	if err := c.input(&in); err != nil {
		return "", err
	}
	if in.Draft != "" && in.Answers != "" {
		return "", problem("answers", "A draft already knows what it answers: give draft or answers.", "Un brouillon sait déjà à quoi il répond : donnez draft ou answers.")
	}
	var set [3][]*mail.Address
	for i, f := range []struct {
		name  string
		typed *string
	}{{"to", in.To}, {"cc", in.Cc}, {"bcc", in.Bcc}} {
		if f.typed == nil {
			continue
		}
		if n := utf8.RuneCountInString(*f.typed); n > maxTyped {
			return "", tooLong(f.name, n, maxTyped)
		}
		var err error
		if set[i], err = recipients(f.name, *f.typed); err != nil {
			return "", err
		}
	}
	if in.Subject != nil {
		if n := utf8.RuneCountInString(*in.Subject); n > maxSubject {
			return "", tooLong("subject", n, maxSubject)
		}
	}
	if in.Text != nil {
		if n := utf8.RuneCountInString(*in.Text); n > maxText {
			return "", tooLong("text", n, maxText)
		}
	}
	var answers []place
	if in.Answers != "" {
		var err error
		if answers, err = placesOf(in.Answers, 1); err != nil {
			return "", err
		}
	}
	out, err := x.change(ctx, c, in.Draft, in.Version, 1<<20, func(s *session, d *draft) error {
		for i, l := range []struct {
			given *string
			into  *[]*mail.Address
		}{{in.To, &d.To}, {in.Cc, &d.Cc}, {in.Bcc, &d.Bcc}} {
			if l.given != nil {
				*l.into = set[i]
			}
		}
		if in.Subject != nil {
			d.Subject = oneLine(*in.Subject, maxSubject+1)
		}
		if len(answers) > 0 {
			if err := s.answer(c, answers[0], d, in.To == nil); err != nil {
				return err
			}
		}
		if in.Text != nil {
			d.Text = plain(*in.Text)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return c.say("The draft is saved. Nothing was sent.", "Le brouillon est enregistré. Rien n'a été envoyé."), c.run.SetData(out)
}

func (s *session) answer(c call, p place, d *draft, fillTo bool) error {
	if err := s.at(p); err != nil {
		return err
	}
	found, err := s.fetch(imap.UIDSetNum(p.uid), rowOptions(), maxHeaders)
	if err != nil {
		return err
	}
	if len(found) == 0 {
		return gone
	}
	head := headOf(found[0].data[0])
	d.answering(p, head)
	h := gomail.Header{Header: head}
	if fillTo {
		d.To, _ = replyTo(h, c.box.account.Address, p.role == sent)
		d.To = d.To[:min(len(d.To), maxRecipients)]
	}
	bodies, err := s.bodies(found)
	if err != nil {
		return err
	}
	text, _, _ := textsOf(found[0].structure, bodies[0])
	d.Quote = quoteOf(h, found[0].arrived, text, c.run.Locale)
	return nil
}

// attach puts files of the person in a draft, and takes some out.
func (x *service) attach(ctx context.Context, c call) (string, error) {
	var in struct {
		Draft, Remove string
		Files         []string
		Version       int
	}
	if err := c.input(&in); err != nil {
		return "", err
	}
	if !draftRe.MatchString(in.Draft) {
		return "", problem("draft", "Save the draft first, then attach files to it.", "Enregistrez d'abord le brouillon, puis joignez-lui des fichiers.")
	}
	out, err := x.change(ctx, c, in.Draft, in.Version, memory, func(_ *session, d *draft) error {
		files := d.files()
		var left []mailread.Part
		remove := strings.Fields(in.Remove)
		for i, f := range d.Files {
			if !slices.Contains(remove, files[i].File) {
				left = append(left, f)
			}
		}
		if len(left)+len(remove) != len(d.Files) {
			return problem("remove", "One of these files is not in the draft.", "L'un de ces fichiers n'est pas dans le brouillon.")
		}
		d.Files = left
		var total int64
		for _, f := range d.Files {
			total += int64(len(f.Data))
		}
		for _, id := range in.Files {
			f, err := c.run.File(ctx, id)
			if err != nil {
				return problem("files", "One of these files did not arrive. Pick it again.", "L'un de ces fichiers n'est pas arrivé. Choisissez-le à nouveau.")
			}
			// In base64, with its line ends.
			if total += int64(len(f.Data)); total/57*78 > maxEmail {
				return tooLarge(total / 57 * 78)
			}
			name := cmp.Or(fileName(f.Name), "file")
			d.Files = append(d.Files, mailread.Part{Name: name, ContentType: fileType(name, f.Data), Data: f.Data})
			if err := d.check(); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return c.say("The files of the draft are saved.", "Les fichiers du brouillon sont enregistrés."), c.run.SetData(out)
}

const maxMoved = 50

// move puts emails elsewhere, or marks them. Nothing is deleted for good.
func (x *service) move(ctx context.Context, c call) (string, error) {
	var in struct{ Messages, To string }
	if err := c.input(&in); err != nil {
		return "", err
	}
	other := map[string]string{"read": "unread", "unread": "read"}[in.To]
	if other == "" && !slices.Contains(roles, role(in.To)) {
		return "", problem("to", "Emails go to inbox, archive, trash, read or unread.", "Les emails vont vers inbox, archive, trash, read ou unread.")
	}
	ids, err := x.places(ctx, c, in.Messages, maxMoved)
	if err != nil {
		return "", err
	}
	groups := byFolder(ids)
	for _, g := range groups {
		if other == "" && !mayMove(g[0].role, role(in.To)) {
			return "", problem("to", "Some of these emails cannot go there. Drafts and sent emails go to trash, and come back from it. Nothing was moved.",
				"Certains de ces emails ne peuvent pas y aller. Les brouillons et les emails envoyés vont dans trash, et en reviennent. Rien n'a été déplacé.")
		}
	}
	unlock, err := x.lock(ctx, c.box.key)
	if err != nil {
		return "", err
	}
	defer unlock()
	if err := x.notLeaving(ctx, c, ids); err != nil {
		return "", err
	}
	type undo struct {
		Messages string `json:"messages"`
		To       string `json:"to"`
	}
	var undos []undo
	err = x.pool.with(ctx, c.box, func(s *session) error {
		undos = nil
		for _, g := range groups {
			if err := s.at(g[0]); err != nil {
				return err
			}
			switch in.To {
			case "read", "unread":
				op := imap.StoreFlagsAdd
				if in.To == "unread" {
					op = imap.StoreFlagsDel
				}
				if err := s.flag(uidsOf(g), op, imap.FlagSeen); err != nil {
					return err
				}
				undos = append(undos, undo{listOf(g), other})
				continue
			}
			to, err := s.needFolder(role(in.To))
			if err != nil {
				return err
			}
			validity, moved, err := s.move(uidsOf(g), to)
			if err != nil {
				return err
			}
			uids, _ := moved.Nums()
			if len(uids) > 0 {
				var there []place
				for _, uid := range uids {
					there = append(there, place{role(in.To), validity, uid})
				}
				undos = append(undos, undo{listOf(there), string(g[0].role)})
			}
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	x.lookSoon(c.box.key)
	return c.say("Done.", "C'est fait."), c.run.SetData(map[string]any{"undo": append([]undo{}, undos...)})
}

// mayMove: drafts and sent emails only go to the trash, and come back.
func mayMove(from, to role) bool {
	own := func(r role) bool { return r == drafts || r == sent }
	return from != to && (!own(from) || to == trash) && (!own(to) || from == trash)
}

func listOf(all []place) string {
	s := make([]string, len(all))
	for i, p := range all {
		s[i] = p.String()
	}
	return strings.Join(s, " ")
}

// notLeaving refuses to move a draft that is being sent, and forgets why one was
// not once it goes.
func (x *service) notLeaving(ctx context.Context, c call, ids []place) error {
	ids = slices.DeleteFunc(slices.Clone(ids), func(p place) bool { return p.role != drafts })
	rows, err := x.db.sendings(ctx, c.box.key)
	if err != nil || len(rows) == 0 || len(ids) == 0 {
		return err
	}
	var marks []string
	err = x.pool.with(ctx, c.box, func(s *session) error {
		marks = nil
		if err := s.at(ids[0]); err != nil {
			return err
		}
		found, err := s.fetch(uidsOf(ids), &imap.FetchOptions{BodySection: []*imap.FetchItemBodySection{headers(headDraft)}}, maxHeaders)
		for _, f := range found {
			mark, _, _ := markOf(headOf(f.data[0]))
			marks = append(marks, mark)
		}
		return err
	})
	if err != nil {
		return err
	}
	for _, r := range rows {
		if !slices.Contains(marks, r.Draft) {
			continue
		}
		if r.State != stateFailed {
			return errDraftLeaving
		}
		if err := x.db.dropFailed(ctx, c.box.key, r.Draft); err != nil {
			return err
		}
	}
	return nil
}

// theDraft reads a draft whole, to send it. release gives its memory back.
func (x *service) theDraft(ctx context.Context, b box, id string) (raw []byte, k kept, release func(), err error) {
	err = x.pool.with(ctx, b, func(s *session) error {
		var ok bool
		var err error
		if k, ok, err = s.findDraft(id); err != nil {
			return err
		}
		if !ok {
			return errDraftGone
		}
		if k.size > maxEmail {
			return tooLarge(k.size)
		}
		hold, err := x.hold(ctx, k.size*3/2)
		if err != nil {
			return err
		}
		s.allow(k.size)
		if raw, err = s.one(k.uid, &imap.FetchItemBodySection{}, k.size+1); err != nil {
			hold()
			return err
		}
		release = hold
		return nil
	})
	return raw, k, release, err
}
