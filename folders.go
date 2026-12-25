package main

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	officeext "github.com/cto-up/office-ext-go"
	"github.com/emersion/go-imap/v2"
)

// role is one of the folders of My mail. The others are left alone.
type role string

const (
	inbox   role = "inbox"
	drafts  role = "drafts"
	sent    role = "sent"
	archive role = "archive"
	trash   role = "trash"

	// maxFolders is how many folders of a mailbox are looked at.
	maxFolders = 1000
)

var roles = []role{inbox, drafts, sent, archive, trash}

// folderNames are what a role is called where the server does not say, the
// first being the name it is made with.
var folderNames = map[role][]string{
	drafts:  {"Drafts", "draft", "brouillons", "brouillon", "entwürfe"},
	sent:    {"Sent", "sent items", "sent messages", "sent mail", "envoyés", "éléments envoyés", "messages envoyés", "gesendet"},
	archive: {"Archive", "archives", "archiv"},
	trash:   {"Trash", "deleted items", "deleted messages", "deleted", "bin", "corbeille", "éléments supprimés", "messages supprimés", "papierkorb"},
}

var folderAttrs = map[role]imap.MailboxAttr{drafts: imap.MailboxAttrDrafts, sent: imap.MailboxAttrSent, archive: imap.MailboxAttrArchive, trash: imap.MailboxAttrTrash}

func roleOf(name string) (role, error) {
	r := role(name)
	if name == "" {
		r = inbox
	}
	if !slices.Contains(roles, r) {
		return "", problem("folder", "The folder is inbox, drafts, sent, archive or trash.", "Le dossier est inbox, drafts, sent, archive ou trash.")
	}
	return r, nil
}

func (s *session) lookAtFolders() error {
	if s.folders != nil {
		return nil
	}
	var options *imap.ListOptions
	if caps := s.client.Caps(); caps.Has(imap.CapSpecialUse) && caps.Has(imap.CapListExtended) {
		options = &imap.ListOptions{ReturnSpecialUse: true}
	}
	cmd := s.client.List("", "*", options)
	var all []*imap.ListData
	for f := cmd.Next(); f != nil; f = cmd.Next() {
		if len(all) < maxFolders && !slices.Contains(f.Attrs, imap.MailboxAttrNoSelect) && !slices.Contains(f.Attrs, imap.MailboxAttrNonExistent) {
			all = append(all, f)
		}
	}
	if err := cmd.Close(); err != nil {
		return err
	}
	found := map[role]string{inbox: "INBOX"}
	for _, f := range all {
		if s.delim == 0 {
			s.delim = f.Delim
		}
		for r, attr := range folderAttrs {
			if found[r] == "" && slices.Contains(f.Attrs, attr) {
				found[r] = f.Mailbox
			}
		}
	}
	for r, names := range folderNames {
		for _, name := range names {
			i := slices.IndexFunc(all, func(f *imap.ListData) bool { return strings.EqualFold(lastPart(f), name) })
			if found[r] == "" && i >= 0 {
				found[r] = all[i].Mailbox
			}
		}
	}
	// Google archives by taking an email out of the inbox: it stays in All Mail.
	if i := slices.IndexFunc(all, func(f *imap.ListData) bool { return slices.Contains(f.Attrs, imap.MailboxAttrAll) }); found[archive] == "" && i >= 0 {
		found[archive] = all[i].Mailbox
	}
	s.folders = found
	return nil
}

func lastPart(f *imap.ListData) string {
	if f.Delim == 0 {
		return f.Mailbox
	}
	return f.Mailbox[strings.LastIndex(f.Mailbox, string(f.Delim))+1:]
}

// folder is the name of a role's folder, "" when the mailbox has none.
func (s *session) folder(r role) (string, error) {
	err := s.lookAtFolders()
	return s.folders[r], err
}

// needFolder makes the folder when there is none.
func (s *session) needFolder(r role) (string, error) {
	name, err := s.folder(r)
	if err != nil || name != "" {
		return name, err
	}
	name = folderNames[r][0]
	err = s.client.Create(name, nil).Wait()
	if err != nil {
		// Another connection may have made it since this one looked.
		s.folders = nil
		if made, again := s.folder(r); again != nil || made != "" {
			return made, again
		}
	}
	if err != nil && s.delim != 0 {
		// Some servers keep every folder under the inbox.
		name = "INBOX" + string(s.delim) + name
		err = s.client.Create(name, nil).Wait()
	}
	if err != nil {
		return "", err
	}
	_ = s.client.Subscribe(name).Wait()
	s.folders[r] = name
	return name, nil
}

// place says where an email is: its folder, and its number there. It is the id
// a page and an agent know; it says nothing of the email, nor of whose it is.
type place struct {
	role     role
	validity uint32
	uid      imap.UID
}

var placeRe = regexp.MustCompile(`^([idsat])\.([0-9]{1,10})\.([0-9]{1,10})$`)

func (p place) String() string { return fmt.Sprintf("%c.%d.%d", p.role[0], p.validity, p.uid) }

func placeOf(id string) (place, bool) {
	m := placeRe.FindStringSubmatch(id)
	if m == nil {
		return place{}, false
	}
	validity, err1 := strconv.ParseUint(m[2], 10, 32)
	uid, err2 := strconv.ParseUint(m[3], 10, 32)
	if err1 != nil || err2 != nil || uid == 0 {
		return place{}, false
	}
	i := slices.IndexFunc(roles, func(r role) bool { return r[0] == m[1][0] })
	return place{roles[i], uint32(validity), imap.UID(uid)}, true
}

// placesOf reads ids separated by spaces.
func placesOf(ids string, most int) ([]place, error) {
	var all []place
	for _, id := range strings.Fields(ids) {
		p, ok := placeOf(id)
		if !ok {
			return nil, errBadID
		}
		if !slices.Contains(all, p) {
			all = append(all, p)
		}
	}
	if n := len(all); n == 0 || n > most {
		return nil, tooMany(n, most)
	}
	return all, nil
}

func tooMany(n, most int) error {
	return problem("messages", fmt.Sprintf("These are %d emails; give 1 to %d.", n, most), fmt.Sprintf("Cela fait %d emails ; donnez-en 1 à %d.", n, most))
}

var errBadID = officeext.Problem{Field: "messages", Message: officeext.Text{"en": "This is not the id of an email.", "fr": "Ce n'est pas l'identifiant d'un email."}}

// at opens the folder of a place, whose numbers must still mean the same.
func (s *session) at(p place) error {
	name, err := s.folder(p.role)
	if err != nil {
		return err
	}
	if name == "" {
		return gone
	}
	data, err := s.open(name)
	if err != nil {
		return err
	}
	if data.UIDValidity != p.validity {
		return gone
	}
	return nil
}
