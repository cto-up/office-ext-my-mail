package main

import (
	"context"
	"errors"
	"sync"
	"time"
)

const (
	// maxOpen are the IMAP connections of all, and maxOpenEach of one person:
	// one to read, one to write, one for what leaves.
	maxOpen     = 60
	maxOpenEach = 3
	idleTime    = 5 * time.Minute
)

// pool keeps signed-in connections a while: opening one takes half a second.
type pool struct {
	dial       func(context.Context, box) (*session, error)
	most, each int
	idleFor    time.Duration
	mu         sync.Mutex
	free       map[key][]*session
	open       map[key]int
	total      int
	over       map[key]bool // disconnected: nothing is kept for it
	changed    chan struct{}
}

func newPool(dial func(context.Context, box) (*session, error)) *pool {
	return &pool{dial: dial, most: maxOpen, each: maxOpenEach, idleFor: idleTime,
		free: map[key][]*session{}, open: map[key]int{}, over: map[key]bool{}, changed: make(chan struct{})}
}

// with does one piece of work on b's mailbox. A connection that was waiting may
// have died: the work is then done again on a new one, so doing it twice must
// be the same as once.
func (p *pool) with(ctx context.Context, b box, work func(*session) error) error {
	for {
		s, err := p.take(ctx, b)
		if err != nil {
			return err
		}
		used := s.used
		err, whole := s.during(ctx, work)
		s.used = true
		lost := errors.Is(err, unreachable)
		p.give(b.key, s, whole && !lost)
		if !lost || !used || ctx.Err() != nil {
			return err
		}
	}
}

func (p *pool) take(ctx context.Context, b box) (*session, error) {
	for {
		p.mu.Lock()
		if s := p.pop(b.key); s != nil {
			p.mu.Unlock()
			if s.dead() {
				p.give(b.key, s, false)
				continue
			}
			return s, nil
		}
		if p.open[b.key] < p.each && (p.total < p.most || p.evict()) {
			p.open[b.key]++
			p.total++
			p.mu.Unlock()
			s, err := p.dial(ctx, b)
			if err != nil {
				p.mu.Lock()
				p.leave(b.key)
				p.mu.Unlock()
			}
			return s, err
		}
		changed := p.changed
		p.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			return nil, busy
		}
	}
}

func (p *pool) pop(k key) *session {
	n := len(p.free[k])
	if n == 0 {
		return nil
	}
	s := p.free[k][n-1]
	p.free[k] = p.free[k][:n-1]
	if n == 1 {
		delete(p.free, k)
	}
	s.idle.Stop()
	return s
}

// evict closes a connection that waits, of anybody.
func (p *pool) evict() bool {
	for k := range p.free {
		s := p.pop(k)
		p.leave(k)
		go s.close()
		return true
	}
	return false
}

func (p *pool) leave(k key) {
	p.total--
	if p.open[k]--; p.open[k] <= 0 {
		delete(p.open, k)
		delete(p.over, k)
	}
	p.tell()
}

func (p *pool) tell() {
	close(p.changed)
	p.changed = make(chan struct{})
}

func (p *pool) give(k key, s *session, good bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !good || p.over[k] || s.dead() {
		p.leave(k)
		go s.close()
		return
	}
	s.idle = time.AfterFunc(p.idleFor, func() { p.expire(k, s) })
	p.free[k] = append(p.free[k], s)
	p.tell()
}

func (p *pool) expire(k key, s *session) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i, f := range p.free[k] {
		if f != s {
			continue
		}
		p.free[k] = append(p.free[k][:i:i], p.free[k][i+1:]...)
		if len(p.free[k]) == 0 {
			delete(p.free, k)
		}
		p.leave(k)
		go s.close()
		return
	}
}

// forget closes what is open for somebody who disconnected.
func (p *pool) forget(k key) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for s := p.pop(k); s != nil; s = p.pop(k) {
		p.leave(k)
		go s.close()
	}
	if p.open[k] > 0 {
		p.over[k] = true
	}
}

func (p *pool) closeAll() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for k := range p.free {
		for s := p.pop(k); s != nil; s = p.pop(k) {
			p.leave(k)
			s.close()
		}
	}
}
