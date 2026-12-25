package main

import (
	"context"
	"errors"
	"sync"
	"time"

	officeext "github.com/cto-up/office-ext-go"
	"github.com/emersion/go-imap/v2"
)

const (
	page = "inbox"
	// watchEvery is how often a mailbox is asked how many emails are unread.
	watchEvery = 5 * time.Minute
	watchTime  = 30 * time.Second
	maxWatches = 4
	// maxWatchWait is the longest wait after failures: a server that refuses a
	// password locks the mailbox when it is asked too often.
	maxWatchWait = time.Hour
)

// watched is what was last told of a mailbox, in memory alone.
type watched struct {
	busy     bool
	told     bool
	unread   uint32
	next     imap.UID
	due      time.Time
	failures int
}

// Work sends what waits, and has the menu say how many emails are unread.
func (x *service) Work(ctx context.Context, all *officeext.Installations) error {
	defer x.pool.closeAll()
	var wg sync.WaitGroup
	defer wg.Wait()
	wg.Go(func() { x.sendAll(ctx, all) })
	hands := make(chan struct{}, maxWatches)
	tick := time.NewTicker(max(x.every/10, 10*time.Millisecond))
	defer tick.Stop()
	for {
		if err := x.watchDue(ctx, all, hands, &wg); err != nil && ctx.Err() == nil {
			x.log.Error("the mailboxes were not looked at", "error", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
	}
}

func (x *service) watchDue(ctx context.Context, all *officeext.Installations, hands chan struct{}, wg *sync.WaitGroup) error {
	list, err := all.List(ctx)
	if err != nil {
		return err
	}
	for _, in := range list {
		mine, err := all.Connections(ctx, in)
		if err != nil {
			return err
		}
		for _, c := range mine {
			w := x.beginWatch(key{in.ID, c.ID})
			if w == nil {
				continue
			}
			wg.Go(func() {
				select {
				case hands <- struct{}{}:
					x.watch(ctx, in, c, w)
					<-hands
				case <-ctx.Done():
				}
			})
		}
	}
	return nil
}

func (x *service) beginWatch(k key) *watched {
	x.mu.Lock()
	defer x.mu.Unlock()
	w := x.watched[k]
	if w == nil {
		w = &watched{}
		x.watched[k] = w
	}
	if w.busy || time.Now().Before(w.due) {
		return nil
	}
	w.busy = true
	return w
}

// lookSoon has a mailbox looked at in the next turn.
func (x *service) lookSoon(k key) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if w := x.watched[k]; w != nil && w.failures == 0 {
		w.due = time.Time{}
	}
}

func (x *service) watch(ctx context.Context, in officeext.Installation, c officeext.Connection, w *watched) {
	short, cancel := context.WithTimeout(ctx, watchTime)
	defer cancel()
	b, err := x.openBox(short, in, c)
	var unread uint32
	var next imap.UID
	if err == nil {
		err = x.pool.with(short, b, func(s *session) error {
			at, err := s.client.Status("INBOX", &imap.StatusOptions{NumUnseen: true, UIDNext: true}).Wait()
			if err == nil {
				next = at.UIDNext
				if at.NumUnseen != nil {
					unread = *at.NumUnseen
				}
			}
			return err
		})
	}
	x.mu.Lock()
	changed := !w.told || w.unread != unread || w.next != next
	x.mu.Unlock()
	if err == nil && changed {
		n := int(min(unread, 1_000_000))
		if err := in.Office.PageChanged(short, officeext.PageChange{Page: page, Connection: c.ID, Count: &n}); err != nil {
			changed = false
			x.log.Warn("Office was not told how many emails are unread", "installation", in.ID, "office", codeOf(err))
		}
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	w.busy = false
	if err != nil {
		w.failures++
		w.due = time.Now().Add(min(x.every<<min(w.failures, 10), maxWatchWait))
		return
	}
	w.failures, w.due = 0, time.Now().Add(x.every)
	if changed {
		w.told, w.unread, w.next = true, unread, next
	}
}

// tell has the page ask again, where it is open.
func (x *service) tell(ctx context.Context, in officeext.Installation, k key) {
	ctx, cancel := context.WithTimeout(ctx, noteTime)
	defer cancel()
	if err := in.Office.PageChanged(ctx, officeext.PageChange{Page: page, Connection: k.connection}); err != nil {
		x.log.Warn("the page was not told of an email", "installation", k.installation, "office", codeOf(err))
	}
}

// codeOf is Office's code, never its words.
func codeOf(err error) string {
	var e *officeext.OfficeError
	if errors.As(err, &e) {
		return e.Code
	}
	return "no answer"
}
