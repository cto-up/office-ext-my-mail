package main

import (
	"bufio"
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/mail"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/cto-up/core-lib/pkg/shared/mailer/mailread"
	"github.com/emersion/go-message"
	gomail "github.com/emersion/go-message/mail"
	"github.com/emersion/go-message/textproto"
)

const (
	// maxEmail is an email as it leaves, its files encoded: 18 MB of them.
	maxEmail = 25 << 20
	// maxText is what a person writes in one email: a page sends 64 KB at most.
	maxText = 60_000
	// maxQuote is what is quoted of the email they answer.
	maxQuote      = 60_000
	maxSubject    = 500
	maxRecipients = 50
	maxFiles      = 20
	maxSentADay   = 200
	// maxReferences is how many identifiers an answer carries: the first of the
	// conversation and the last ones, as RFC 5322 has it.
	maxReferences = 20
	maxName       = 100
	maxFileName   = 150
)

// What a draft says of itself, for this service alone: none leaves with it.
const (
	headDraft    = "X-Office-Draft"
	headPrepared = "X-Office-Prepared-By"
	headAnswers  = "X-Office-Answers"
	// headWritten is how many characters the person wrote: what they answer is
	// quoted after them.
	headWritten = "X-Office-Written"
)

// draft is one a person writes. It is kept nowhere but in their mailbox.
type draft struct {
	ID      string
	Version int
	// Save tells one save from another, for a save done again after the
	// connection broke.
	Save string
	// Prepared is the AI agent that wrote it last, "" for the person.
	Prepared string
	// Answers is the email it answers.
	Answers     string
	To, Cc, Bcc []*mail.Address
	Subject     string
	Text        string
	// Quote is the email it answers, after the text when it leaves.
	Quote      string
	InReplyTo  string
	References []string
	Files      []mailread.Part
}

var (
	draftRe = regexp.MustCompile(`^[A-Z2-7]{26}$`)
	markRe  = regexp.MustCompile(`^([A-Z2-7]{26})\.([0-9]{1,9})\.([A-Z2-7]{1,26})$`)
	// idRe is what an identifier may be in a header of ours: a stranger's email
	// holds any text there.
	idRe    = regexp.MustCompile(`^[!-;=?-~]{1,500}$`)
	replyRe = regexp.MustCompile(`(?i)^\s*(re|r[ée]p|aw|sv)\s*:`)
)

// markOf reads X-Office-Draft.
func markOf(head message.Header) (id string, version int, save string) {
	m := markRe.FindStringSubmatch(strings.TrimSpace(head.Get(headDraft)))
	if m == nil {
		return "", 0, ""
	}
	version, _ = strconv.Atoi(m[2])
	return m[1], version, m[3]
}

func headOf(raw []byte) message.Header {
	h, err := textproto.ReadHeader(bufio.NewReader(io.MultiReader(bytes.NewReader(raw), strings.NewReader("\r\n\r\n"))))
	if err != nil {
		return message.Header{}
	}
	return message.Header{Header: h}
}

func readDraft(raw []byte) draft {
	head := headOf(raw)
	h := gomail.Header{Header: head}
	var d draft
	d.ID, d.Version, d.Save = markOf(head)
	prepared, _ := head.Text(headPrepared)
	d.Prepared = oneLine(prepared, maxName)
	if p, ok := placeOf(strings.TrimSpace(head.Get(headAnswers))); ok {
		d.Answers = p.String()
	}
	d.To, d.Cc, d.Bcc = people(h, "To"), people(h, "Cc"), people(h, "Bcc")
	d.Subject = subjectOf(h)
	if ids := idsIn(h, "In-Reply-To"); len(ids) > 0 {
		d.InReplyTo = ids[0]
	}
	d.References = idsIn(h, "References")
	var text string
	text, _, d.Files = mailread.Message(bytes.NewReader(raw), maxEmail)
	d.Text, d.Quote = written(head, strings.TrimSuffix(plain(text), "\n"))
	return d
}

// written parts what the person wrote from what is quoted after it.
func written(head message.Header, text string) (own, quote string) {
	n, err := strconv.Atoi(head.Get(headWritten))
	all := []rune(text)
	if err != nil || n < 0 || n+len(quoteGap) > len(all) || string(all[n:n+len(quoteGap)]) != quoteGap {
		return text, ""
	}
	return string(all[:n]), string(all[n+len(quoteGap):])
}

const quoteGap = "\n\n"

var anglesRe = regexp.MustCompile(`<([^<>\s]+)>`)

// idsIn reads identifiers as they come: many have no @, which RFC 5322 wants.
func idsIn(h gomail.Header, field string) []string {
	var ids []string
	for _, m := range anglesRe.FindAllStringSubmatch(h.Get(field), 1000) {
		ids = append(ids, m[1])
	}
	return ids
}

func idIn(h gomail.Header) string {
	if ids := idsIn(h, "Message-ID"); len(ids) > 0 {
		return ids[0]
	}
	return ""
}

func subjectOf(h gomail.Header) string {
	s, err := h.Subject()
	if err != nil {
		s = h.Get("Subject")
	}
	return oneLine(s, maxSubject)
}

// people reads a list of addresses as well as it can: one bad address must not
// hide the others.
func people(h gomail.Header, field string) []*mail.Address {
	var all []*mail.Address
	add := func(list []*gomail.Address) {
		for _, a := range list {
			address := oneLine(a.Address, maxAddress)
			if address != "" && !slices.ContainsFunc(all, func(o *mail.Address) bool { return strings.EqualFold(o.Address, address) }) {
				all = append(all, &mail.Address{Name: oneLine(a.Name, maxName), Address: address})
			}
		}
	}
	list, err := h.AddressList(field)
	if err == nil {
		add(list)
		return all
	}
	for _, piece := range strings.Split(h.Get(field), ",") {
		if list, err := gomail.ParseAddressList(piece); err == nil {
			add(list)
		}
	}
	return all
}

// recipients reads what a person typed: "Léa <lea@x.fr>, ana@y.fr".
func recipients(field, typed string) ([]*mail.Address, error) {
	typed = strings.Trim(strings.NewReplacer(";", ",", "\n", ",", "\r", ",").Replace(typed), ", ")
	if typed == "" {
		return nil, nil
	}
	list, err := gomail.ParseAddressList(typed)
	if err != nil {
		return nil, problem(field, "One of these addresses is not complete. Write them as lea@example.com, with commas between.",
			"L'une de ces adresses n'est pas complète. Écrivez-les comme lea@example.com, séparées par des virgules.")
	}
	var all []*mail.Address
	for i, a := range list {
		if len(a.Address) > maxAddress || !addressRe.MatchString(a.Address) {
			return nil, problem(field, fmt.Sprintf("Address %d is not one an email can be sent to.", i+1), fmt.Sprintf("L'adresse n° %d n'est pas une adresse où envoyer un email.", i+1))
		}
		if n := utf8.RuneCountInString(a.Name); n > maxName {
			return nil, tooLong(field, n, maxName)
		}
		if !slices.ContainsFunc(all, func(o *mail.Address) bool { return strings.EqualFold(o.Address, a.Address) }) {
			all = append(all, &mail.Address{Name: oneLine(a.Name, maxName+1), Address: a.Address})
		}
	}
	return all, nil
}

// addressRe leaves out what would need SMTPUTF8, or end a command.
var addressRe = regexp.MustCompile("^[A-Za-z0-9.!#$%&'*+/=?^_`{|}~-]{1,64}@([A-Za-z0-9-]{1,63}\\.)+[A-Za-z0-9-]{2,63}$")

func (d draft) everybody() []string {
	var all []string
	for _, a := range slices.Concat(d.To, d.Cc, d.Bcc) {
		if !slices.ContainsFunc(all, func(o string) bool { return strings.EqualFold(o, a.Address) }) {
			all = append(all, a.Address)
		}
	}
	return all
}

func (d draft) check() error {
	if n := len(d.everybody()); n > maxRecipients {
		return problem("to", fmt.Sprintf("These are %d recipients; the limit is %d. Nothing was changed.", n, maxRecipients),
			fmt.Sprintf("Cela fait %d destinataires ; la limite est de %d. Rien n'a été changé.", n, maxRecipients))
	}
	if n := utf8.RuneCountInString(d.Subject); n > maxSubject {
		return tooLong("subject", n, maxSubject)
	}
	if n := utf8.RuneCountInString(d.Text); n > maxText {
		return tooLong("text", n, maxText)
	}
	if n := len(d.Files); n > maxFiles {
		return problem("files", fmt.Sprintf("These are %d files; the limit is %d. Nothing was changed.", n, maxFiles),
			fmt.Sprintf("Cela fait %d fichiers ; la limite est de %d. Rien n'a été changé.", n, maxFiles))
	}
	return nil
}

func references(ids []string) []string {
	var kept []string
	for _, id := range ids {
		if idRe.MatchString(id) {
			kept = append(kept, id)
		}
	}
	if len(kept) > maxReferences {
		kept = append(kept[:1:1], kept[len(kept)-maxReferences+1:]...)
	}
	return kept
}

// messageID is the same each time a draft is saved or sent: a mailbox that gets
// it twice can tell.
func (d draft) messageID(from account) string {
	return strings.ToLower(d.ID) + "@" + strings.ToLower(from.domain())
}

// writer writes the draft as an email, the same each time it is called.
func (d draft) writer(from account, at time.Time) func(io.Writer) error {
	var h gomail.Header
	h.Set("Mime-Version", "1.0")
	if refs := references(d.References); len(refs) > 0 {
		h.SetMsgIDList("References", refs)
	}
	if idRe.MatchString(d.InReplyTo) {
		h.SetMsgIDList("In-Reply-To", []string{d.InReplyTo})
	}
	h.SetMessageID(d.messageID(from))
	h.SetDate(at)
	h.SetSubject(d.Subject)
	for _, l := range []struct {
		field string
		list  []*mail.Address
	}{{"Bcc", d.Bcc}, {"Cc", d.Cc}, {"To", d.To}, {"From", []*mail.Address{{Name: from.Name, Address: from.Address}}}} {
		if len(l.list) > 0 {
			h.SetAddressList(l.field, forWriting(l.list))
		}
	}
	if d.Answers != "" {
		h.Set(headAnswers, d.Answers)
	}
	if d.Prepared != "" {
		h.SetText(headPrepared, d.Prepared)
	}
	body := []byte(d.Text + "\n")
	if d.Quote != "" {
		body = []byte(d.Text + quoteGap + d.Quote + "\n")
		h.Set(headWritten, strconv.Itoa(utf8.RuneCountInString(d.Text)))
	}
	h.Set(headDraft, fmt.Sprintf("%s.%d.%s", d.ID, d.Version, d.Save))

	var text message.Header
	text.SetContentType("text/plain", map[string]string{"charset": "utf-8"})
	text.Set("Content-Transfer-Encoding", "quoted-printable")
	return func(w io.Writer) error {
		if len(d.Files) == 0 {
			for f := text.Fields(); f.Next(); {
				h.Set(f.Key(), f.Value())
			}
			e, err := message.CreateWriter(w, h.Header)
			return errors.Join(err, put(e, body))
		}
		h.SetContentType("multipart/mixed", map[string]string{"boundary": "office-" + d.ID + "-" + d.Save})
		e, err := message.CreateWriter(w, h.Header)
		if err != nil {
			return err
		}
		part, err := e.CreatePart(text)
		if err := errors.Join(err, put(part, body)); err != nil {
			return err
		}
		for _, f := range d.Files {
			var head gomail.AttachmentHeader
			head.SetContentType(writtenType(f.ContentType), nil)
			head.Set("Content-Transfer-Encoding", "base64")
			head.SetFilename(f.Name)
			part, err := e.CreatePart(head.Header)
			if err := errors.Join(err, put(part, f.Data)); err != nil {
				return err
			}
		}
		return e.Close()
	}
}

func writtenType(t string) string {
	// A message cannot be written in base64 (RFC 2046, 5.2.1).
	if t == "" || strings.HasPrefix(t, "multipart/") || strings.HasPrefix(t, "message/") {
		return "application/octet-stream"
	}
	return t
}

func forWriting(list []*mail.Address) []*gomail.Address {
	out := make([]*gomail.Address, len(list))
	for i, a := range list {
		out[i] = &gomail.Address{Name: a.Name, Address: a.Address}
	}
	return out
}

func put(w *message.Writer, b []byte) error {
	if w == nil {
		return nil
	}
	_, err := w.Write(b)
	return errors.Join(err, w.Close())
}

type counter int64

func (c *counter) Write(p []byte) (int, error) { *c += counter(len(p)); return len(p), nil }

func sizeOf(write func(io.Writer) error) (int64, error) {
	var n counter
	err := write(&n)
	return int64(n), err
}

func tooLarge(n int64) error {
	mb := (n + 1<<20 - 1) >> 20
	return problem("files",
		fmt.Sprintf("With its files this email is %d MB as it is sent; the limit is %d MB, about 18 MB of files. Nothing was added: take one out, or send a link.", mb, maxEmail>>20),
		fmt.Sprintf("Avec ses fichiers, cet email fait %d Mo une fois envoyé ; la limite est de %d Mo, soit environ 18 Mo de fichiers. Rien n'a été ajouté : retirez-en un, ou envoyez un lien.", mb, maxEmail>>20))
}

// leaving is a draft as it is sent, from what the mailbox holds: without what
// was written for us, nor who gets a hidden copy unless it is for Sent.
func leaving(raw []byte, at time.Time, forSent bool) (func(io.Writer) error, int64, error) {
	from := bytes.NewReader(raw)
	r := bufio.NewReader(from)
	head, err := textproto.ReadHeader(r)
	if err != nil {
		return nil, 0, fmt.Errorf("read the draft: %w", gone)
	}
	for _, name := range []string{headDraft, headPrepared, headAnswers, headWritten} {
		head.Del(name)
	}
	if !forSent {
		head.Del("Bcc")
	}
	h := gomail.Header{Header: message.Header{Header: head}}
	h.SetDate(at)
	var top bytes.Buffer
	if err := textproto.WriteHeader(&top, h.Header.Header); err != nil {
		return nil, 0, fmt.Errorf("read the draft: %w", gone)
	}
	body := raw[len(raw)-r.Buffered()-from.Len():]
	return func(w io.Writer) error {
		_, err := w.Write(top.Bytes())
		if err == nil {
			_, err = w.Write(body)
		}
		return err
	}, int64(top.Len() + len(body)), nil
}

// answering fills what a draft takes from the email it answers.
func (d *draft) answering(p place, head message.Header) {
	h := gomail.Header{Header: head}
	d.Answers = p.String()
	id := idIn(h)
	d.InReplyTo = id
	d.References = idsIn(h, "References")
	if len(d.References) == 0 {
		d.References = idsIn(h, "In-Reply-To")
	}
	if id != "" {
		d.References = append(d.References, id)
	}
	if d.Subject == "" {
		d.Subject = answerSubject(subjectOf(h))
	}
}

// quoteOf is an email under the answer to it, as mail programs write it.
func quoteOf(h gomail.Header, at time.Time, text, locale string) string {
	who := ""
	if from := people(h, "From"); len(from) > 0 {
		who = cmp.Or(from[0].Name, from[0].Address)
	}
	text = strings.TrimSpace(text)
	if text == "" || who == "" {
		return ""
	}
	first := "On " + at.UTC().Format("2006-01-02 15:04 MST") + ", " + who + " wrote:"
	if locale == "fr" {
		first = "Le " + at.UTC().Format("02/01/2006 15:04 MST") + ", " + who + " a écrit :"
	}
	return first + "\n> " + strings.ReplaceAll(cut(text, maxQuote), "\n", "\n> ")
}

func answerSubject(s string) string {
	if s == "" || replyRe.MatchString(s) {
		return s
	}
	return oneLine("Re: "+s, maxSubject)
}

// replyTo is who gets an answer to an email, and who gets a copy when all do.
func replyTo(h gomail.Header, own string, wasSent bool) (to, cc []*mail.Address) {
	to = people(h, "Reply-To")
	if len(to) == 0 {
		to = people(h, "From")
	}
	if wasSent {
		to = people(h, "To")
	}
	has := func(list []*mail.Address, address string) bool {
		return slices.ContainsFunc(list, func(a *mail.Address) bool { return strings.EqualFold(a.Address, address) })
	}
	for _, a := range slices.Concat(people(h, "To"), people(h, "Cc")) {
		if !strings.EqualFold(a.Address, own) && !has(to, a.Address) && !has(cc, a.Address) {
			cc = append(cc, a)
		}
	}
	return to, cc
}

// fileName keeps what follows the last folder separator, of either system, and
// leaves out what would hide or change how the name reads.
func fileName(name string) string {
	name = strings.ToValidUTF8(name, "_")
	name = name[strings.LastIndexAny(name, `/\`)+1:]
	name = strings.Trim(strings.Map(func(r rune) rune {
		switch {
		case unicode.IsControl(r), unicode.Is(unicode.Cf, r):
			return -1
		case strings.ContainsRune(`<>:"|?*`, r):
			return '_'
		}
		return r
	}, name), ". ")
	if utf8.RuneCountInString(name) <= maxFileName {
		return name
	}
	ext := path.Ext(name)
	if len(ext) > 20 {
		ext = ""
	}
	return string([]rune(strings.TrimSuffix(name, ext))[:maxFileName-len(ext)]) + ext
}

func fileType(name string, data []byte) string {
	if t, _, err := mime.ParseMediaType(mime.TypeByExtension(strings.ToLower(path.Ext(name)))); err == nil {
		return t
	}
	t, _, _ := mime.ParseMediaType(http.DetectContentType(data))
	return t
}
