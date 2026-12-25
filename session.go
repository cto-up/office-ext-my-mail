package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"slices"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/cto-up/core-lib/pkg/shared/egress"
	officeext "github.com/cto-up/office-ext-go"
	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

const (
	imapPort = 993
	// usualBytes is what a mail server may say for one piece of work, unless
	// it is asked for more: one that never stops ends there.
	usualBytes = 12 << 20
	// maxPart is what is read of one text of an email, still encoded.
	maxPart = 1 << 20
	// maxHeaders is what is read of one email's headers.
	maxHeaders = 32 << 10
)

// session is one signed-in IMAP connection.
type session struct {
	conn    *measured
	client  *imapclient.Client
	folders map[role]string
	delim   rune
	used    bool
	idle    *time.Timer
}

// box is a person's mailbox: who it is, where, and how to open it.
type box struct {
	key
	servers
	in      officeext.Installation
	account account
}

type key struct{ installation, connection string }

func (x *service) dial(ctx context.Context, b box) (s *session, err error) {
	err = b.signingIn(ctx, func(err error) bool { return errors.Is(err, loginRefused) }, func(way access) (err error) {
		s, err = x.dialWith(ctx, b, way)
		return err
	})
	return s, err
}

func (x *service) dialWith(ctx context.Context, b box, way access) (*session, error) {
	dialer := tls.Dialer{NetDialer: egress.MailDialer(), Config: &tls.Config{MinVersion: tls.VersionTLS12, ServerName: b.IMAP}}
	dialer.NetDialer.Timeout = reachTime
	conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(b.IMAP, strconv.Itoa(x.imapPort)))
	if err != nil {
		return nil, faultOf(ctx, err)
	}
	m := &measured{Conn: conn}
	m.left.Store(usualBytes)
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	s := &session{conn: m, client: imapclient.New(m, nil)}
	if err := way.imap(s.client); err != nil {
		s.close()
		if no := (*imap.Error)(nil); errors.As(err, &no) {
			return nil, loginRefused
		}
		return nil, faultOf(ctx, err)
	}
	return s, nil
}

func (s *session) close() { _ = s.client.Close() }

func (s *session) dead() bool {
	select {
	case <-s.client.Closed():
		return true
	default:
		return s.client.State() == imap.ConnStateLogout
	}
}

// during does one piece of work: the end of ctx closes the connection, as the
// client waits for ever on a server that stops answering.
func (s *session) during(ctx context.Context, work func(*session) error) (err error, whole bool) {
	s.conn.left.Store(usualBytes)
	stop := context.AfterFunc(ctx, func() { _ = s.conn.Close() })
	err = faultOf(ctx, work(s))
	return err, stop()
}

// allow lets the server say n bytes more: a file was asked of it.
func (s *session) allow(n int64) { s.conn.left.Add(n + n/16) }

// measured ends a server that never stops talking.
type measured struct {
	net.Conn
	left atomic.Int64
}

func (m *measured) Read(p []byte) (int, error) {
	left := m.left.Load()
	if left <= 0 {
		return 0, io.ErrUnexpectedEOF
	}
	n, err := m.Conn.Read(p[:min(int64(len(p)), left)])
	m.left.Add(-int64(n))
	return n, err
}

// fetched is what was asked of one email.
type fetched struct {
	uid       imap.UID
	seq       uint32
	flags     []imap.Flag
	arrived   time.Time
	size      int64
	structure imap.BodyStructure
	// data are the sections, in the order asked.
	data [][]byte
}

func (f fetched) has(flag imap.Flag) bool { return slices.Contains(f.flags, flag) }

// fetch keeps at most limit bytes of each section, whatever the server sends.
func (s *session) fetch(set imap.NumSet, options *imap.FetchOptions, limit int64) ([]fetched, error) {
	options.UID = true
	cmd := s.client.Fetch(set, options)
	var all []fetched
	var failed error
	for msg := cmd.Next(); msg != nil; msg = cmd.Next() {
		f := fetched{seq: msg.SeqNum, data: make([][]byte, len(options.BodySection))}
		n := 0
		for item := msg.Next(); item != nil; item = msg.Next() {
			switch item := item.(type) {
			case imapclient.FetchItemDataUID:
				f.uid = item.UID
			case imapclient.FetchItemDataFlags:
				f.flags = item.Flags
			case imapclient.FetchItemDataRFC822Size:
				f.size = item.Size
			case imapclient.FetchItemDataInternalDate:
				f.arrived = item.Time
			case imapclient.FetchItemDataBodyStructure:
				f.structure = item.BodyStructure
			case imapclient.FetchItemDataBodySection:
				at := n
				if i := slices.IndexFunc(options.BodySection, func(o *imap.FetchItemBodySection) bool {
					return o.Specifier == item.Section.Specifier && slices.Equal(o.Part, item.Section.Part)
				}); i >= 0 {
					at = i
				}
				n++
				if item.Literal == nil || at >= len(f.data) {
					continue
				}
				var b bytes.Buffer
				b.Grow(int(min(item.Literal.Size(), limit)) + bytes.MinRead)
				_, err := b.ReadFrom(io.LimitReader(item.Literal, limit))
				f.data[at], failed = b.Bytes(), errors.Join(failed, err)
			}
		}
		if f.uid != 0 && wanted(set, f) {
			all = append(all, f)
		}
	}
	return all, errors.Join(cmd.Close(), failed)
}

// wanted is false for what a server says of an email nobody asked about.
func wanted(set imap.NumSet, f fetched) bool {
	switch set := set.(type) {
	case imap.UIDSet:
		return set.Contains(f.uid)
	case imap.SeqSet:
		return set.Contains(f.seq)
	}
	return false
}

func (s *session) one(uid imap.UID, section *imap.FetchItemBodySection, limit int64) ([]byte, error) {
	section.Peek = true
	found, err := s.fetch(imap.UIDSetNum(uid), &imap.FetchOptions{BodySection: []*imap.FetchItemBodySection{section}}, limit)
	if err != nil {
		return nil, err
	}
	if len(found) == 0 {
		return nil, gone
	}
	return found[0].data[0], nil
}

func (s *session) open(folder string) (*imap.SelectData, error) {
	return s.client.Select(folder, nil).Wait()
}

func (s *session) append(folder string, size int64, flags []imap.Flag, at time.Time, write func(io.Writer) error) (*imap.AppendData, error) {
	cmd := s.client.Append(folder, size, &imap.AppendOptions{Flags: flags, Time: at})
	if err := write(cmd); err != nil {
		// The rest of the text is still owed to the server.
		_ = s.conn.Close()
		return nil, err
	}
	if err := cmd.Close(); err != nil {
		return nil, err
	}
	return cmd.Wait()
}

func (s *session) flag(uids imap.UIDSet, op imap.StoreFlagsOp, flags ...imap.Flag) error {
	return s.client.Store(uids, &imap.StoreFlags{Op: op, Silent: true, Flags: flags}, nil).Close()
}

// remove deletes emails of the open folder, and those only: without UIDPLUS
// they are marked deleted, which every list here leaves out.
func (s *session) remove(uids imap.UIDSet) error {
	if err := s.flag(uids, imap.StoreFlagsAdd, imap.FlagDeleted); err != nil {
		return err
	}
	if !s.client.Caps().Has(imap.CapUIDPlus) {
		return nil
	}
	return s.client.UIDExpunge(uids).Close()
}

// move answers the new numbers, nil when the server does not say them.
func (s *session) move(uids imap.UIDSet, to string) (validity uint32, moved imap.UIDSet, err error) {
	if s.client.Caps().Has(imap.CapMove) {
		data, err := s.client.Move(uids, to).Wait()
		if err != nil {
			return 0, nil, err
		}
		moved, _ = data.DestUIDs.(imap.UIDSet)
		return data.UIDValidity, moved, nil
	}
	data, err := s.client.Copy(uids, to).Wait()
	if err != nil {
		return 0, nil, err
	}
	return data.UIDValidity, data.DestUIDs, s.remove(uids)
}
