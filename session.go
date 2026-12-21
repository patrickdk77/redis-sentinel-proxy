package main

import (
	"errors"
	"io"
	"log"
	"net"
	"sync/atomic"
	"time"
)

var (
	resetCmd     = []byte("*1\r\n$5\r\nRESET\r\n")
	errDrainBad  = errors.New("bad reply while draining")
	errDrainRest = errors.New("unexpected reply after RESET")
	errDrainMix  = errors.New("session tainted while draining")
)

type session struct {
	client *net.TCPConn
	redis  *net.TCPConn
	pool   *connPool

	sent     atomic.Int64
	answered atomic.Int64
	tainted  atomic.Bool
	draining atomic.Bool
	ended    atomic.Bool

	req  reqFramer
	rep  replyFramer
	gone bool
}

type downResult struct {
	err  error
	kept bool
}

func proxyPooled(client *net.TCPConn, p *connPool, stop <-chan struct{}) {
	from := client.RemoteAddr().String()
	to := p.addr.String()
	redis, err := p.get()
	if err != nil {
		log.Printf("[PROXY %s => %s] Can't establish connection: %s\n", from, to, err)
		client.Close()
		return
	}
	pooledSession(client, redis, p, stop)
}

func pooledSession(client, redis *net.TCPConn, p *connPool, stop <-chan struct{}) {
	from := client.RemoteAddr().String()
	to := p.addr.String()
	if *debug {
		log.Printf("[PROXY %s => %s] New pooled connection\n", from, to)
	}
	s := &session{client: client, redis: redis, pool: p}
	up := make(chan error, 1)
	down := make(chan downResult, 1)
	go s.upstream(up)
	go s.downstream(down)

	kept := false
	upCh, downCh := up, down
wait:
	for upCh != nil || downCh != nil {
		select {
		case <-stop:
			s.ended.Store(true)
			break wait
		case err := <-upCh:
			upCh = nil
			if err != nil {
				break wait
			}
		case r := <-downCh:
			downCh = nil
			kept = r.kept
			if r.err != nil || kept {
				break wait
			}
		}
	}
	client.Close()
	if !kept {
		_ = redis.Close()
	}
	if upCh != nil {
		_ = <-upCh
	}
	if kept {
		_ = redis.SetDeadline(time.Time{})
		p.put(redis)
	}
	if downCh != nil {
		<-downCh
	}
	if *debug {
		if kept {
			log.Printf("[PROXY %s => %s] Closing connection, backend back in pool\n", from, to)
		} else {
			log.Printf("[PROXY %s => %s] Closing connection\n", from, to)
		}
	}
}

func (s *session) upstream(done chan<- error) {
	buf := make([]byte, 32*1024)
	for {
		n, err := s.client.Read(buf)
		if n > 0 {
			if !s.tainted.Load() {
				cmds, ok := s.req.feed(buf[:n])
				s.sent.Add(cmds)
				if !ok {
					s.tainted.Store(true)
				}
			}
			if _, werr := s.redis.Write(buf[:n]); werr != nil {
				done <- werr
				return
			}
		}
		if err == nil {
			continue
		}
		if s.poolable() {
			done <- s.startDrain()
			return
		}
		s.tainted.Store(true)
		if err == io.EOF {
			err = s.redis.CloseWrite()
		}
		done <- err
		return
	}
}

func (s *session) poolable() bool {
	return !s.tainted.Load() && s.req.boundary() && !s.ended.Load() && !s.pool.isClosed() &&
		s.answered.Load() == s.sent.Load()
}

func (s *session) startDrain() error {
	s.draining.Store(true)
	until := time.Now().Add(timeoutDur())
	_ = s.client.SetWriteDeadline(until)
	_ = s.redis.SetDeadline(until)
	_, err := s.redis.Write(resetCmd)
	return err
}

func (s *session) downstream(done chan<- downResult) {
	buf := make([]byte, 32*1024)
	for {
		n, err := s.redis.Read(buf)
		if n > 0 {
			if s.draining.Load() {
				kept, derr := s.drainChunk(buf[:n])
				if derr != nil || kept {
					s.ended.Store(true)
					done <- downResult{err: derr, kept: kept}
					return
				}
			} else if werr := s.replyChunk(buf[:n]); werr != nil {
				s.ended.Store(true)
				done <- downResult{err: werr}
				return
			}
		}
		if err == nil {
			continue
		}
		s.ended.Store(true)
		switch {
		case s.draining.Load():
			if err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			done <- downResult{err: err}
		case err == io.EOF && s.gone:
			done <- downResult{err: net.ErrClosed}
		case err == io.EOF:
			done <- downResult{err: s.client.CloseWrite()}
		default:
			done <- downResult{err: err}
		}
		return
	}
}

func (s *session) replyChunk(b []byte) error {
	if !s.tainted.Load() {
		s.count(b)
	}
	return s.forward(b)
}

func (s *session) count(b []byte) {
	for len(b) > 0 {
		n, end := s.rep.next(b)
		if s.rep.bad {
			s.tainted.Store(true)
			return
		}
		b = b[n:]
		if !end {
			continue
		}
		if s.rep.push() || s.answered.Load() >= s.sent.Load() {
			s.tainted.Store(true)
			return
		}
		s.answered.Add(1)
	}
}

func (s *session) forward(b []byte) error {
	if !s.gone {
		_, err := s.client.Write(b)
		s.gone = err != nil
	}
	if s.gone && s.tainted.Load() {
		return net.ErrClosed
	}
	return nil
}

func (s *session) drainChunk(b []byte) (bool, error) {
	if s.tainted.Load() {
		return false, errDrainMix
	}
	for len(b) > 0 {
		n, end := s.rep.next(b)
		if s.rep.bad {
			return false, errDrainBad
		}
		b = b[n:]
		switch {
		case !end:
		case s.rep.isReset() && len(b) == 0:
			return true, nil
		default:
			return false, errDrainRest
		}
	}
	return false, nil
}
