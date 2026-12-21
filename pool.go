package main

import (
	"bufio"
	"errors"
	"fmt"
	"log"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	resetPending = iota
	resetYes
	resetNo
)

type idleConn struct {
	c    *net.TCPConn
	used time.Time
}

type connPool struct {
	addr    *net.TCPAddr
	label   string
	idleFor time.Duration
	minIdle int
	timeout time.Duration
	debug   bool
	user    string
	pass    string
	done    chan struct{}
	wg      sync.WaitGroup

	mu      sync.Mutex
	idle    []idleConn
	dialing int
	state   int
	closed  bool
}

func newPool(addr *net.TCPAddr, label string) *connPool {
	p := &connPool{addr: addr, label: label, idleFor: poolIdle, minIdle: poolMinIdle,
		timeout: timeoutDur(), debug: *debug, user: *username, pass: *redisPassword, done: make(chan struct{})}
	if p.pass == "" {
		p.pass = *password
	}
	retry, reap := poolRetry, poolReap
	p.wg.Add(2)
	go func() {
		defer p.wg.Done()
		p.detect(retry)
	}()
	go func() {
		defer p.wg.Done()
		p.reaper(reap)
	}()
	return p
}

func (p *connPool) wait() {
	p.wg.Wait()
}

func (p *connPool) supported() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.state == resetYes && !p.closed
}

func (p *connPool) isClosed() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.closed
}

func (p *connPool) close() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	close(p.done)
	idle := p.idle
	p.idle = nil
	p.mu.Unlock()
	for _, ic := range idle {
		ic.c.Close()
	}
}

func (p *connPool) put(c *net.TCPConn) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		c.Close()
		return
	}
	p.idle = append(p.idle, idleConn{c: c, used: time.Now()})
	p.mu.Unlock()
}

func (p *connPool) pop() *net.TCPConn {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := len(p.idle)
	if n == 0 {
		return nil
	}
	c := p.idle[n-1].c
	p.idle[n-1] = idleConn{}
	p.idle = p.idle[:n-1]
	return c
}

func (p *connPool) get() (*net.TCPConn, error) {
	for c := p.pop(); c != nil; c = p.pop() {
		if alive(c) {
			p.refill()
			return c, nil
		}
		c.Close()
	}
	p.refill()
	conn, err := net.DialTimeout("tcp", p.addr.String(), p.timeout)
	if err != nil {
		return nil, err
	}
	return conn.(*net.TCPConn), nil
}

func (p *connPool) refill() {
	p.mu.Lock()
	n := 0
	if !p.closed && p.state == resetYes {
		n = p.minIdle - len(p.idle) - p.dialing
	}
	if n > 0 {
		p.dialing += n
		p.wg.Add(n)
	}
	p.mu.Unlock()
	for i := 0; i < n; i++ {
		go func() {
			defer p.wg.Done()
			p.dialSpare()
		}()
	}
}

func (p *connPool) dialSpare() {
	conn, err := net.DialTimeout("tcp", p.addr.String(), p.timeout)
	p.mu.Lock()
	p.dialing--
	if err != nil {
		p.mu.Unlock()
		if p.debug {
			log.Printf("[POOL] Can't open spare connection to %s: %s", p.addr.String(), err)
		}
		return
	}
	if p.closed {
		p.mu.Unlock()
		conn.Close()
		return
	}
	p.idle = append(p.idle, idleConn{c: conn.(*net.TCPConn), used: time.Now()})
	p.mu.Unlock()
}

func (p *connPool) reaper(every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-p.done:
			return
		case now := <-t.C:
			p.reap(now)
			p.refill()
		}
	}
}

func (p *connPool) reap(now time.Time) {
	p.mu.Lock()
	var drop []*net.TCPConn
	keep := p.idle[:0]
	for _, ic := range p.idle {
		if alive(ic.c) {
			keep = append(keep, ic)
		} else {
			drop = append(drop, ic.c)
		}
	}
	old := 0
	for old < len(keep) && len(keep)-old > p.minIdle && now.Sub(keep[old].used) > p.idleFor {
		drop = append(drop, keep[old].c)
		old++
	}
	n := copy(p.idle, keep[old:])
	for i := n; i < len(p.idle); i++ {
		p.idle[i] = idleConn{}
	}
	p.idle = p.idle[:n]
	p.mu.Unlock()
	for _, c := range drop {
		c.Close()
	}
}

func (p *connPool) setState(s int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.state = s
}

func (p *connPool) detect(retry time.Duration) {
	addr := p.addr.String()
	for {
		version, final, err := p.masterVersion()
		if p.isClosed() {
			return
		}
		if err != nil && !final {
			log.Printf("[POOL] %s %s version check failed, retrying in %v: %s", p.label, addr, retry, err)
			select {
			case <-p.done:
				return
			case <-time.After(retry):
			}
			continue
		}
		if err != nil {
			p.setState(resetNo)
			log.Printf("[POOL] %s %s version check failed, pooling off: %s", p.label, addr, err)
			return
		}
		ok, perr := resetSupported(version)
		switch {
		case perr != nil:
			p.setState(resetNo)
			log.Printf("[POOL] %s %s runs redis_version %s, pooling off: %s", p.label, addr, version, perr)
		case ok:
			p.setState(resetYes)
			log.Printf("[POOL] %s %s runs redis_version %s, pooling on", p.label, addr, version)
			p.refill()
		default:
			p.setState(resetNo)
			log.Printf("[POOL] %s %s runs redis_version %s, pooling off, RESET needs 6.2.0", p.label, addr, version)
		}
		return
	}
}

func (p *connPool) masterVersion() (string, bool, error) {
	addr := p.addr.String()
	conn, err := net.DialTimeout("tcp", addr, p.timeout)
	if err != nil {
		return "", false, err
	}
	defer conn.Close()
	m := &sentinel{kind: strings.ToLower(p.label), addr: addr, conn: conn, r: bufio.NewReader(conn), timeout: p.timeout, debug: p.debug}
	if p.pass != "" {
		args := []string{"AUTH", p.pass}
		if p.user != "" {
			args = []string{"AUTH", p.user, p.pass}
		}
		reply, err := m.do(args...)
		if err != nil {
			return "", false, err
		}
		if e, ok := reply.(respError); ok {
			return "", !transient(e), e
		}
	}
	reply, err := m.do("INFO", "server")
	if err != nil {
		return "", false, err
	}
	if e, ok := reply.(respError); ok {
		return "", !transient(e), e
	}
	text, _ := reply.(string)
	for _, line := range strings.Split(text, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "redis_version:"); ok {
			return v, false, nil
		}
	}
	return "", true, errors.New("no redis_version in INFO server")
}

func transient(e respError) bool {
	for _, prefix := range []string{"LOADING", "BUSY", "MASTERDOWN", "TRYAGAIN", "ERR max number of clients reached"} {
		if strings.HasPrefix(string(e), prefix) {
			return true
		}
	}
	return false
}

func resetSupported(version string) (bool, error) {
	parts := strings.Split(version, ".")
	if len(parts) > 3 {
		return false, fmt.Errorf("can't read version %q", version)
	}
	var have [3]uint64
	for i, part := range parts {
		n, err := strconv.ParseUint(part, 10, 32)
		if err != nil {
			return false, fmt.Errorf("can't read version %q", version)
		}
		have[i] = n
	}
	want := [3]uint64{6, 2, 0}
	for i := range want {
		if have[i] != want[i] {
			return have[i] > want[i], nil
		}
	}
	return true, nil
}
