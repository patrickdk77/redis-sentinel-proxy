package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeMaster struct {
	l net.Listener

	mu        sync.Mutex
	version   string
	info      string
	user      string
	pass      string
	resetMode string
	hangInfo  bool
	queue     map[string][]string
	auths     [][]string
	accepts   int
	nextID    int
	conns     map[int]net.Conn
	gone      map[int]bool
	resets    map[int]int
	eofAt     map[int]time.Time
	raw       map[int]*strings.Builder
	data      map[string]string
}

type rawLog struct {
	f  *fakeMaster
	id int
}

func (w rawLog) Write(p []byte) (int, error) {
	w.f.mu.Lock()
	defer w.f.mu.Unlock()
	return w.f.raw[w.id].Write(p)
}

type masterConn struct {
	id     int
	name   string
	multi  bool
	queued int
}

func newFakeMaster(t *testing.T, version string) *fakeMaster {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return startFakeMaster(t, l, version)
}

func startFakeMaster(t *testing.T, l net.Listener, version string) *fakeMaster {
	f := &fakeMaster{
		l:       l,
		version: version,
		conns:   map[int]net.Conn{},
		gone:    map[int]bool{},
		resets:  map[int]int{},
		eofAt:   map[int]time.Time{},
		queue:   map[string][]string{},
		raw:     map[int]*strings.Builder{},
		data:    map[string]string{},
	}
	t.Cleanup(f.close)
	go f.accept()
	return f
}

func (f *fakeMaster) addr() string { return f.l.Addr().String() }

func (f *fakeMaster) set(fn func(f *fakeMaster)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

func (f *fakeMaster) close() {
	f.l.Close()
	f.kill()
}

func (f *fakeMaster) kill() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.conns {
		c.Close()
	}
}

func (f *fakeMaster) ids() []int {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []int
	for id := 1; id <= f.nextID; id++ {
		out = append(out, id)
	}
	return out
}

func (f *fakeMaster) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.accepts
}

func (f *fakeMaster) isGone(id int) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.gone[id]
}

func (f *fakeMaster) resetsFor(id int) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.resets[id]
}

func (f *fakeMaster) eofTime(id int) time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.eofAt[id]
}

func (f *fakeMaster) received(id int) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.raw[id] == nil {
		return ""
	}
	return f.raw[id].String()
}

func (f *fakeMaster) authList() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([][]string(nil), f.auths...)
}

func (f *fakeMaster) accept() {
	for {
		c, err := f.l.Accept()
		if err != nil {
			return
		}
		f.mu.Lock()
		f.accepts++
		f.nextID++
		id := f.nextID
		f.conns[id] = c
		f.raw[id] = &strings.Builder{}
		f.mu.Unlock()
		go f.serve(c, id)
	}
}

func readCmd(r *bufio.Reader) ([]string, error) {
	b, err := r.Peek(1)
	if err != nil {
		return nil, err
	}
	if b[0] != '*' {
		line, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		return strings.Fields(line), nil
	}
	v, err := readReply(r)
	if err != nil {
		return nil, err
	}
	arr, _ := v.([]interface{})
	args := make([]string, len(arr))
	for i, a := range arr {
		args[i], _ = a.(string)
	}
	return args, nil
}

func (f *fakeMaster) serve(c net.Conn, id int) {
	defer func() {
		c.Close()
		f.mu.Lock()
		f.gone[id] = true
		delete(f.conns, id)
		f.mu.Unlock()
	}()
	r := bufio.NewReader(io.TeeReader(c, rawLog{f, id}))
	st := &masterConn{id: id}
	for {
		args, err := readCmd(r)
		if err != nil {
			return
		}
		if done, err := f.special(c, r, st, args); err != nil {
			return
		} else if done {
			continue
		}
		out, quit := f.handle(st, args)
		if out != "" {
			if _, err := c.Write([]byte(out)); err != nil {
				return
			}
		}
		if quit {
			return
		}
	}
}

const tick = ">1\r\n+tick\r\n"

func (f *fakeMaster) special(c net.Conn, r *bufio.Reader, st *masterConn, args []string) (bool, error) {
	if len(args) == 0 {
		return false, nil
	}
	id := st.id
	num := func(i int) int {
		n, _ := strconv.Atoi(args[i])
		return n
	}
	switch strings.ToUpper(args[0]) {
	case "TRICKLE":
		n := num(1)
		if _, err := c.Write([]byte(fmt.Sprintf("$%d\r\n%s", n, strings.Repeat("x", n)))); err != nil {
			return true, err
		}
		time.Sleep(200 * time.Millisecond)
		_, err := c.Write([]byte("\r\n"))
		return true, err
	case "BLOCK":
		for {
			if _, err := r.ReadByte(); err != nil {
				break
			}
		}
		f.mu.Lock()
		f.eofAt[id] = time.Now()
		f.mu.Unlock()
		return true, io.EOF
	case "RST":
		c.(*net.TCPConn).SetLinger(0)
		return true, io.EOF
	case "PUSHBIG":
		n := num(1)
		_, err := c.Write([]byte(fmt.Sprintf("+OK\r\n>1\r\n$%d\r\n%s\r\n", n, strings.Repeat("x", n))))
		return true, err
	case "PUSHRST":
		n := num(1)
		c.SetWriteDeadline(time.Now().Add(300 * time.Millisecond))
		c.Write([]byte(fmt.Sprintf("+OK\r\n>1\r\n$%d\r\n%s\r\n", n, strings.Repeat("x", n))))
		c.(*net.TCPConn).SetLinger(0)
		return true, io.EOF
	case "STALL":
		if _, err := c.Write([]byte(fmt.Sprintf("$%d\r\n", 1<<20))); err != nil {
			return true, err
		}
		for i := 0; i < num(1); i++ {
			time.Sleep(time.Duration(num(2)) * time.Millisecond)
			if _, err := c.Write([]byte("tick")); err != nil {
				return true, err
			}
		}
		c.(*net.TCPConn).CloseWrite()
		time.Sleep(time.Second)
		return true, io.EOF
	case "INFO":
		f.mu.Lock()
		hang := f.hangInfo
		f.mu.Unlock()
		if !hang {
			return false, nil
		}
		io.Copy(io.Discard, r)
		return true, io.EOF
	case "RESET":
		f.mu.Lock()
		f.resets[id]++
		mode := f.resetMode
		f.mu.Unlock()
		*st = masterConn{id: id}
		switch mode {
		case "hang":
			return true, nil
		case "close":
			return true, io.EOF
		case "pushes":
			for i := 0; i < 30; i++ {
				if _, err := c.Write([]byte(tick)); err != nil {
					return true, err
				}
				time.Sleep(100 * time.Millisecond)
			}
			return true, io.EOF
		}
		out := map[string]string{
			"":         "+RESET\r\n",
			"push":     ">2\r\n" + bulk("note") + bulk("late") + "+RESET\r\n",
			"reply":    "+OK\r\n",
			"trailing": "+RESET\r\n+OK\r\n",
			"garbage":  "|1\r\n",
		}[mode]
		_, err := c.Write([]byte(out))
		return true, err
	}
	return false, nil
}

func (f *fakeMaster) handle(st *masterConn, args []string) (string, bool) {
	if len(args) == 0 {
		return "", false
	}
	cmd := strings.ToUpper(args[0])
	if cmd == "SLEEP" {
		ms, _ := strconv.Atoi(args[1])
		time.Sleep(time.Duration(ms) * time.Millisecond)
		return "+OK\r\n", false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if q := f.queue[cmd]; len(q) > 0 {
		f.queue[cmd] = q[1:]
		return q[0], q[0] == ""
	}
	if st.multi && cmd != "EXEC" {
		st.queued++
		return "+QUEUED\r\n", false
	}
	switch cmd {
	case "PING":
		return "+PONG\r\n", false
	case "ECHO":
		return bulk(args[1]), false
	case "QUIT":
		return "+OK\r\n", true
	case "AUTH":
		f.auths = append(f.auths, args[1:])
		want := []string{f.pass}
		if f.user != "" {
			want = []string{f.user, f.pass}
		}
		if slices.Equal(args[1:], want) {
			return "+OK\r\n", false
		}
		return "-WRONGPASS invalid username-password pair or user is disabled.\r\n", false
	case "INFO":
		if f.info != "" {
			return f.info, false
		}
		return bulk("# Server\r\nredis_version:" + f.version + "\r\nrun_id:abc\r\n"), false
	case "SET":
		f.data[args[1]] = args[2]
		return "+OK\r\n", false
	case "GET":
		v, ok := f.data[args[1]]
		if !ok {
			return "$-1\r\n", false
		}
		return bulk(v), false
	case "BIG":
		n, _ := strconv.Atoi(args[1])
		return bulk(strings.Repeat("x", n)), false
	case "SUBSCRIBE":
		return "*3\r\n" + bulk("subscribe") + bulk(args[1]) + ":1\r\n", false
	case "MULTI":
		st.multi = true
		return "+OK\r\n", false
	case "EXEC":
		if !st.multi {
			return "-ERR EXEC without MULTI\r\n", false
		}
		out := fmt.Sprintf("*%d\r\n", st.queued) + strings.Repeat("+OK\r\n", st.queued)
		st.multi, st.queued = false, 0
		return out, false
	case "PUSH":
		return ">2\r\n" + bulk("note") + bulk("x") + "+OK\r\n", false
	case "EXTRA":
		return "+OK\r\n+OK\r\n", false
	case "ATTR":
		return "|1\r\n+a\r\n+b\r\n+OK\r\n", false
	case "CLIENT":
		switch strings.ToUpper(args[1]) {
		case "ID":
			return fmt.Sprintf(":%d\r\n", st.id), false
		case "SETNAME":
			st.name = args[2]
			return "+OK\r\n", false
		case "GETNAME":
			if st.name == "" {
				return "$-1\r\n", false
			}
			return bulk(st.name), false
		}
	}
	return "-ERR unknown command\r\n", false
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func idleCount(p *connPool) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.idle)
}

func waitIdle(t *testing.T, p *connPool, n int) {
	t.Helper()
	waitFor(t, fmt.Sprintf("%d idle connections", n), func() bool { return idleCount(p) == n })
}

func currentPool() *connPool {
	_, _, p := masterState()
	return p
}

func stopPooling() {
	masterMu.Lock()
	p := masterPool
	masterPool = nil
	masterMu.Unlock()
	if p != nil {
		p.close()
		p.wait()
	}
	*pooling = false
	*redisPassword = ""
}

func setPoolTimes(t *testing.T, retry, reap, idle time.Duration) {
	oldRetry, oldReap, oldIdle := poolRetry, poolReap, poolIdle
	poolRetry, poolReap, poolIdle = retry, reap, idle
	t.Cleanup(func() { poolRetry, poolReap, poolIdle = oldRetry, oldReap, oldIdle })
}

func poolServe(t *testing.T) *net.TCPListener {
	t.Helper()
	reset(t)
	*pooling = true
	t.Cleanup(stopPooling)
	return startServe(t)
}

func startPool(t *testing.T, fm *fakeMaster) (*net.TCPListener, *connPool) {
	t.Helper()
	l := poolServe(t)
	setTestMaster(t, fm.addr())
	p := currentPool()
	waitFor(t, "pooling on", p.supported)
	waitIdle(t, p, 2)
	return l, p
}

type tclient struct {
	t *testing.T
	c *net.TCPConn
	r *bufio.Reader
}

func dialPool(t *testing.T, l *net.TCPListener) *tclient {
	t.Helper()
	c := dialProxy(t, l).(*net.TCPConn)
	return &tclient{t: t, c: c, r: bufio.NewReader(c)}
}

func (c *tclient) write(s string) {
	c.t.Helper()
	if _, err := c.c.Write([]byte(s)); err != nil {
		c.t.Fatal(err)
	}
}

func (c *tclient) do(args ...string) interface{} {
	c.t.Helper()
	c.write(mb(args...))
	v, err := readReply(c.r)
	if err != nil {
		c.t.Fatalf("%s: %v", debugCmd(args), err)
	}
	return v
}

func (c *tclient) expect(want string) {
	c.t.Helper()
	b := make([]byte, len(want))
	if _, err := io.ReadFull(c.r, b); err != nil || string(b) != want {
		c.t.Fatalf("read %q, %v, want %q", b, err, want)
	}
}

func (c *tclient) id() int {
	c.t.Helper()
	v := c.do("CLIENT", "ID")
	s, _ := v.(string)
	n, err := strconv.Atoi(s)
	if err != nil {
		c.t.Fatalf("CLIENT ID reply %#v", v)
	}
	return n
}

func (c *tclient) quiet() {
	c.t.Helper()
	c.c.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	b, err := c.r.ReadByte()
	var ne net.Error
	if !errors.As(err, &ne) || !ne.Timeout() {
		c.t.Fatalf("extra data %q, %v", b, err)
	}
	c.c.SetReadDeadline(time.Now().Add(3 * time.Second))
}

func TestPoolFloor(t *testing.T) {
	fm := newFakeMaster(t, "7.2.4")
	_, p := startPool(t, fm)
	time.Sleep(50 * time.Millisecond)
	if n, m := idleCount(p), fm.count(); n != 2 || m != 3 {
		t.Fatalf("%d idle, %d connections, want 2 idle after detection plus 2", n, m)
	}
}

func TestPoolReuse(t *testing.T) {
	fm := newFakeMaster(t, "7.2.4")
	l, p := startPool(t, fm)
	c1 := dialPool(t, l)
	id1 := c1.id()
	waitIdle(t, p, 2)
	c1.c.Close()
	waitIdle(t, p, 3)
	for i := 0; i < 3; i++ {
		c := dialPool(t, l)
		if id := c.id(); id != id1 {
			t.Fatalf("client %d got backend %d, want %d", i+2, id, id1)
		}
		if got := c.do("PING"); got != "PONG" {
			t.Fatalf("PING %v", got)
		}
		c.c.Close()
		waitIdle(t, p, 3)
	}
	if n := fm.resetsFor(id1); n != 4 {
		t.Fatalf("%d RESETs on the reused backend, want 4", n)
	}
	if n := fm.count(); n != 4 {
		t.Fatalf("%d connections to the master, want 4", n)
	}
}

func TestPoolRefillAfterGets(t *testing.T) {
	fm := newFakeMaster(t, "7.2.4")
	l, p := startPool(t, fm)
	for i := 1; i <= 3; i++ {
		c := dialPool(t, l)
		c.do("PING")
		waitIdle(t, p, 2)
		waitFor(t, "spare accepted", func() bool { return fm.count() >= 3+i })
		time.Sleep(20 * time.Millisecond)
		if n := fm.count(); n != 3+i {
			t.Fatalf("after %d held clients: %d connections, want %d", i, n, 3+i)
		}
	}
}

func TestPoolBurst(t *testing.T) {
	fm := newFakeMaster(t, "7.2.4")
	_, p := startPool(t, fm)
	const n = 20
	conns := make([]*net.TCPConn, n)
	var wg sync.WaitGroup
	for i := range conns {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, err := p.get()
			if err != nil {
				t.Error(err)
				return
			}
			conns[i] = c
		}()
	}
	wg.Wait()
	defer func() {
		for _, c := range conns {
			if c != nil {
				c.Close()
			}
		}
	}()
	waitIdle(t, p, 2)
	time.Sleep(100 * time.Millisecond)
	if m := idleCount(p); m != 2 {
		t.Fatalf("%d idle after a burst, want 2", m)
	}
	if m := fm.count(); m != 1+n+2 {
		t.Fatalf("%d connections, want %d: detection, %d held, 2 idle", m, 1+n+2, n)
	}
}

func noReset(t *testing.T, fm *fakeMaster, id int) {
	t.Helper()
	if got := fm.received(id); strings.Contains(got, "RESET") || fm.resetsFor(id) != 0 {
		t.Fatalf("RESET written to backend %d: %q", id, got)
	}
}

func TestPoolNoLeak(t *testing.T) {
	t.Run("small pipeline", func(t *testing.T) {
		fm := newFakeMaster(t, "7.2.4")
		l, p := startPool(t, fm)
		timeoutms = 3000
		c1 := dialPool(t, l)
		id1 := c1.id()
		waitIdle(t, p, 2)
		c1.write(mb("SET", "k", "v") + mb("GET", "k") + mb("PING") + mb("BLOCK"))
		waitFor(t, "pipeline received", func() bool { return strings.Contains(fm.received(id1), "BLOCK") })
		start := time.Now()
		c1.c.Close()
		waitFor(t, "master saw EOF", func() bool { return !fm.eofTime(id1).IsZero() })
		if d := fm.eofTime(id1).Sub(start); d > time.Second {
			t.Fatalf("master saw the client leave after %v", d)
		}
		waitFor(t, "backend closed", func() bool { return fm.isGone(id1) })
		noReset(t, fm, id1)
		waitConns(t, 0)
		if n := idleCount(p); n != 2 {
			t.Fatalf("%d idle connections, want only the 2 spares", n)
		}
		c2 := dialPool(t, l)
		if id := c2.id(); id == id1 {
			t.Fatalf("backend %d reused after the client left with replies due", id)
		}
		c2.write(mb("PING"))
		c2.expect("+PONG\r\n")
		c2.quiet()
	})
	t.Run("large replies", func(t *testing.T) {
		fm := newFakeMaster(t, "7.2.4")
		l, p := startPool(t, fm)
		c1 := dialPool(t, l)
		id1 := c1.id()
		waitIdle(t, p, 2)
		c1.write(strings.Repeat(mb("BIG", "100000"), 50) + mb("PING"))
		c1.c.Close()
		waitFor(t, "backend closed", func() bool { return fm.isGone(id1) })
		noReset(t, fm, id1)
		waitConns(t, 0)
		c2 := dialPool(t, l)
		if id := c2.id(); id == id1 {
			t.Fatalf("backend %d reused", id)
		}
		c2.write(mb("PING"))
		c2.expect("+PONG\r\n")
		c2.quiet()
		if n := idleCount(p); n != 2 {
			t.Fatalf("%d idle connections, want 2", n)
		}
	})
}

func TestPoolBlockingCommandSeesEOF(t *testing.T) {
	fm := newFakeMaster(t, "7.2.4")
	l, p := startPool(t, fm)
	timeoutms = 3000
	c := dialPool(t, l)
	id := c.id()
	waitIdle(t, p, 2)
	c.write(mb("BLOCK"))
	waitFor(t, "BLOCK received", func() bool { return strings.Contains(fm.received(id), "BLOCK") })
	start := time.Now()
	c.c.Close()
	waitFor(t, "master saw EOF", func() bool { return !fm.eofTime(id).IsZero() })
	if d := fm.eofTime(id).Sub(start); d > time.Second {
		t.Fatalf("blocked command saw the client leave after %v, TIMEOUTMS is %v", d, timeoutDur())
	}
	waitFor(t, "backend closed", func() bool { return fm.isGone(id) })
	noReset(t, fm, id)
	waitConns(t, 0)
	if n := idleCount(p); n != 2 {
		t.Fatalf("%d idle connections, want only the 2 spares", n)
	}
}

func TestPoolHalfClose(t *testing.T) {
	fm := newFakeMaster(t, "7.2.4")
	l, p := startPool(t, fm)
	c1 := dialPool(t, l)
	id1 := c1.id()
	waitIdle(t, p, 2)
	slow := timeoutDur() + 300*time.Millisecond
	c1.write(mb("PING") + mb("ECHO", "hi") + mb("SLEEP", strconv.Itoa(int(slow.Milliseconds()))) + mb("BIG", "200000"))
	start := time.Now()
	c1.c.CloseWrite()
	b, err := io.ReadAll(c1.r)
	want := "+PONG\r\n$2\r\nhi\r\n+OK\r\n" + bulk(strings.Repeat("x", 200000))
	if err != nil || string(b) != want {
		t.Fatalf("got %d bytes, %v, want %d bytes", len(b), err, len(want))
	}
	if d := time.Since(start); d < slow {
		t.Fatalf("replies done after %v, before the %v command finished", d, slow)
	}
	waitFor(t, "backend closed", func() bool { return fm.isGone(id1) })
	noReset(t, fm, id1)
	waitConns(t, 0)
	if n := idleCount(p); n != 2 {
		t.Fatalf("%d idle connections, want only the 2 spares", n)
	}
}

func TestPoolResetAfterReplies(t *testing.T) {
	t.Run("read then close", func(t *testing.T) {
		fm := newFakeMaster(t, "7.2.4")
		l, p := startPool(t, fm)
		c := dialPool(t, l)
		id := c.id()
		waitIdle(t, p, 2)
		c.write(mb("TRICKLE", "5000"))
		c.expect(bulk(strings.Repeat("x", 5000)))
		c.c.Close()
		waitIdle(t, p, 3)
		if n := fm.resetsFor(id); n != 1 {
			t.Fatalf("%d RESETs, want 1", n)
		}
	})
	t.Run("close before the reply", func(t *testing.T) {
		fm := newFakeMaster(t, "7.2.4")
		l, p := startPool(t, fm)
		c := dialPool(t, l)
		id := c.id()
		waitIdle(t, p, 2)
		c.write(mb("TRICKLE", "5000"))
		waitFor(t, "TRICKLE received", func() bool { return strings.Contains(fm.received(id), "TRICKLE") })
		c.c.Close()
		waitFor(t, "backend closed", func() bool { return fm.isGone(id) })
		noReset(t, fm, id)
		waitConns(t, 0)
		if n := idleCount(p); n != 2 {
			t.Fatalf("%d idle connections, want only the 2 spares", n)
		}
	})
}

func TestPoolPushDuringDrain(t *testing.T) {
	for _, mode := range []string{"push", "pushes"} {
		t.Run(mode, func(t *testing.T) {
			fm := newFakeMaster(t, "7.2.4")
			l, p := startPool(t, fm)
			fm.set(func(f *fakeMaster) { f.resetMode = mode })
			c := dialPool(t, l)
			id := c.id()
			waitIdle(t, p, 2)
			start := time.Now()
			c.c.Close()
			waitConns(t, 0)
			if d := time.Since(start); d > timeoutDur()/2 {
				t.Fatalf("drain with a push ended after %v, want at the push", d)
			}
			waitFor(t, "backend closed", func() bool { return fm.isGone(id) })
			if n := fm.resetsFor(id); n != 1 {
				t.Fatalf("%d RESETs, want 1", n)
			}
			if n := idleCount(p); n != 2 {
				t.Fatalf("%d idle connections, want only the 2 spares", n)
			}
		})
	}
}

func TestPoolNotReused(t *testing.T) {
	cases := []struct {
		name string
		run  func(c *tclient)
	}{
		{"subscribe", func(c *tclient) {
			c.write(mb("SUBSCRIBE", "ch"))
			c.expect("*3\r\n" + bulk("subscribe") + bulk("ch") + ":1\r\n")
		}},
		{"lower case psubscribe", func(c *tclient) {
			c.write(mb("psubscribe", "ch"))
			c.expect("-ERR unknown command\r\n")
		}},
		{"client tracking", func(c *tclient) {
			c.write(mb("CLIENT", "TRACKING", "ON"))
			c.expect("-ERR unknown command\r\n")
		}},
		{"push received", func(c *tclient) {
			c.write(mb("PUSH"))
			c.expect(">2\r\n" + bulk("note") + bulk("x") + "+OK\r\n")
		}},
		{"client reply", func(c *tclient) {
			c.write(mb("client", "reply", "off"))
			c.expect("-ERR unknown command\r\n")
		}},
		{"inline", func(c *tclient) {
			c.write("PING\r\n")
			c.expect("+PONG\r\n")
		}},
		{"mid command", func(c *tclient) {
			c.write("*2\r\n$3\r\nGET\r\n")
		}},
		{"mid command half close", func(c *tclient) {
			c.write(mb("PING") + "*2\r\n$3\r\nGET\r\n")
			c.c.CloseWrite()
			c.expect("+PONG\r\n")
		}},
		{"non canonical", func(c *tclient) {
			c.write("*1\r\n$04\r\nPING\r\n")
		}},
		{"reply without command", func(c *tclient) {
			c.write(mb("EXTRA"))
			c.expect("+OK\r\n+OK\r\n")
			c.write(mb("PING"))
			c.expect("+PONG\r\n")
		}},
		{"reply the framer rejects", func(c *tclient) {
			c.write(mb("ATTR"))
			c.expect("|1\r\n+a\r\n+b\r\n+OK\r\n")
			c.write(mb("PING"))
			c.expect("+PONG\r\n")
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fm := newFakeMaster(t, "7.2.4")
			l, p := startPool(t, fm)
			c := dialPool(t, l)
			id := c.id()
			waitIdle(t, p, 2)
			tc.run(c)
			c.c.Close()
			waitFor(t, "backend closed", func() bool { return fm.isGone(id) })
			if n := idleCount(p); n != 2 {
				t.Fatalf("%d idle connections, want only the 2 spares", n)
			}
			noReset(t, fm, id)
			c2 := dialPool(t, l)
			if id2 := c2.id(); id2 == id {
				t.Fatalf("closed backend %d handed out again", id)
			}
		})
	}
}

func TestPoolDrainTimeout(t *testing.T) {
	fm := newFakeMaster(t, "7.2.4")
	l, p := startPool(t, fm)
	fm.set(func(f *fakeMaster) { f.resetMode = "hang" })
	c := dialPool(t, l)
	id := c.id()
	waitIdle(t, p, 2)
	c.do("PING")
	c.c.CloseWrite()
	start := time.Now()
	if b, err := io.ReadAll(c.r); err != nil || len(b) != 0 {
		t.Fatalf("got %q, %v", b, err)
	}
	if d := time.Since(start); d < timeoutDur()/2 || d > 2*timeoutDur() {
		t.Fatalf("client closed after %v, want about the drain timeout %v", d, timeoutDur())
	}
	waitFor(t, "backend closed", func() bool { return fm.isGone(id) })
	if n := fm.resetsFor(id); n != 1 {
		t.Fatalf("%d RESETs, want 1", n)
	}
	if n := idleCount(p); n != 2 {
		t.Fatalf("%d idle connections, want only the 2 spares", n)
	}
}

func TestPoolDrainFailures(t *testing.T) {
	for _, mode := range []string{"reply", "trailing", "garbage", "close"} {
		t.Run(mode, func(t *testing.T) {
			fm := newFakeMaster(t, "7.2.4")
			l, p := startPool(t, fm)
			timeoutms = 3000
			fm.set(func(f *fakeMaster) { f.resetMode = mode })
			c := dialPool(t, l)
			id := c.id()
			waitIdle(t, p, 2)
			start := time.Now()
			c.c.Close()
			waitConns(t, 0)
			if d := time.Since(start); d > timeoutDur()/2 {
				t.Fatalf("failed drain ended after %v, want it before the %v deadline", d, timeoutDur())
			}
			waitFor(t, "backend closed", func() bool { return fm.isGone(id) })
			if n := fm.resetsFor(id); n != 1 {
				t.Fatalf("%d RESETs, want 1", n)
			}
			if n := idleCount(p); n != 2 {
				t.Fatalf("%d idle connections, want only the 2 spares", n)
			}
			c2 := dialPool(t, l)
			if id2 := c2.id(); id2 == id {
				t.Fatalf("backend %d reused after a failed drain", id)
			}
		})
	}
}

func TestPoolPushes(t *testing.T) {
	fm := newFakeMaster(t, "7.2.4")
	l, p := startPool(t, fm)
	fm.set(func(f *fakeMaster) { f.resetMode = "push" })
	c1 := dialPool(t, l)
	id1 := c1.id()
	waitIdle(t, p, 2)
	c1.write(mb("PUSH") + mb("PING"))
	c1.expect(">2\r\n" + bulk("note") + bulk("x") + "+OK\r\n+PONG\r\n")
	c1.c.Close()
	waitFor(t, "backend closed", func() bool { return fm.isGone(id1) })
	noReset(t, fm, id1)
	if n := idleCount(p); n != 2 {
		t.Fatalf("%d idle connections, want only the 2 spares", n)
	}
	c2 := dialPool(t, l)
	if id := c2.id(); id == id1 {
		t.Fatalf("backend %d that received a push handed out again", id)
	}
	c2.write(mb("PING"))
	c2.expect("+PONG\r\n")
	c2.quiet()
}

func TestPoolClientReset(t *testing.T) {
	t.Run("after every reply", func(t *testing.T) {
		fm := newFakeMaster(t, "7.2.4")
		l, p := startPool(t, fm)
		c := dialPool(t, l)
		id := c.id()
		waitIdle(t, p, 2)
		c.c.SetLinger(0)
		c.c.Close()
		waitIdle(t, p, 3)
		if n := fm.resetsFor(id); n != 1 {
			t.Fatalf("%d RESETs, want 1", n)
		}
	})
	t.Run("reply due", func(t *testing.T) {
		fm := newFakeMaster(t, "7.2.4")
		l, p := startPool(t, fm)
		c := dialPool(t, l)
		id := c.id()
		waitIdle(t, p, 2)
		c.write(mb("SLEEP", "2000"))
		waitFor(t, "SLEEP received", func() bool { return strings.Contains(fm.received(id), "SLEEP") })
		start := time.Now()
		c.c.SetLinger(0)
		c.c.Close()
		waitConns(t, 0)
		if d := time.Since(start); d > time.Second {
			t.Fatalf("session ended %v after the reset, want before the reply", d)
		}
		waitFor(t, "backend closed", func() bool { return fm.isGone(id) })
		noReset(t, fm, id)
		if n := idleCount(p); n != 2 {
			t.Fatalf("%d idle connections, want only the 2 spares", n)
		}
	})
}

func TestPoolClientStopsReading(t *testing.T) {
	fm := newFakeMaster(t, "7.2.4")
	l, p := startPool(t, fm)
	c := dialPool(t, l)
	c.c.SetReadBuffer(4096)
	id := c.id()
	waitIdle(t, p, 2)
	c.write(mb("PUSHBIG", strconv.Itoa(32<<20)))
	c.expect("+OK\r\n")
	time.Sleep(500 * time.Millisecond)
	start := time.Now()
	c.c.CloseWrite()
	waitConns(t, 0)
	if d := time.Since(start); d < timeoutDur()*8/10 || d > 2*timeoutDur() {
		t.Fatalf("session ended %v after the client stopped reading, want about %v", d, timeoutDur())
	}
	waitFor(t, "backend closed", func() bool { return fm.isGone(id) })
	if n := idleCount(p); n != 2 {
		t.Fatalf("%d idle connections, want only the 2 spares", n)
	}
}

func floodUntilBlocked(t *testing.T, c *net.TCPConn, chunk []byte) {
	t.Helper()
	for i := 0; i < 1000; i++ {
		c.SetWriteDeadline(time.Now().Add(time.Second))
		_, err := c.Write(chunk)
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			return
		}
		if err != nil {
			t.Fatalf("flood: %v", err)
		}
	}
	t.Fatal("writes never blocked")
}

func TestPoolClientGone(t *testing.T) {
	cases := []struct {
		name  string
		cmd   string
		flood string
		early bool
	}{
		{"untainted", mb("STALL", "80", "50"), "*0\r\n", false},
		{"tainted", "STALL 80 50\r\n", "x", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fm := newFakeMaster(t, "7.2.4")
			l, p := startPool(t, fm)
			c := dialPool(t, l)
			id := c.id()
			waitIdle(t, p, 2)
			c.write(tc.cmd)
			floodUntilBlocked(t, c.c, []byte(strings.Repeat(tc.flood, 1<<20/len(tc.flood))))
			start := time.Now()
			c.c.SetLinger(0)
			c.c.Close()
			for activeConns.Load() != 0 {
				if time.Since(start) > 10*time.Second {
					t.Fatalf("%d active connections, want 0", activeConns.Load())
				}
				time.Sleep(5 * time.Millisecond)
			}
			if d := time.Since(start); (d < time.Second) != tc.early {
				t.Fatalf("session ended %v after the client reset, want it to end at once %v", d, tc.early)
			}
			waitFor(t, "backend closed", func() bool { return fm.isGone(id) })
			if n := idleCount(p); n != 2 {
				t.Fatalf("%d idle connections, want only the 2 spares", n)
			}
		})
	}
}

func TestPoolRedisFails(t *testing.T) {
	cases := []struct {
		name string
		run  func(c *tclient)
	}{
		{"eof", func(c *tclient) {
			c.write(mb("QUIT"))
			c.expect("+OK\r\n")
			if _, err := c.r.ReadByte(); err != io.EOF {
				t.Fatalf("read after the master closed: %v, want EOF", err)
			}
		}},
		{"reset", func(c *tclient) {
			c.write(mb("RST"))
			if b, err := io.ReadAll(c.r); err != nil || len(b) != 0 {
				t.Fatalf("read after the master reset: %q, %v, want EOF", b, err)
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fm := newFakeMaster(t, "7.2.4")
			l, p := startPool(t, fm)
			c := dialPool(t, l)
			id := c.id()
			waitIdle(t, p, 2)
			tc.run(c)
			c.c.Close()
			waitConns(t, 0)
			waitFor(t, "backend closed", func() bool { return fm.isGone(id) })
			if n := idleCount(p); n != 2 {
				t.Fatalf("%d idle connections, want only the 2 spares", n)
			}
		})
	}
}

func TestPoolResetWriteFails(t *testing.T) {
	fm := newFakeMaster(t, "7.2.4")
	l, p := startPool(t, fm)
	timeoutms = 2000
	c := dialPool(t, l)
	c.c.SetReadBuffer(4096)
	id := c.id()
	waitIdle(t, p, 2)
	c.write(mb("PUSHRST", strconv.Itoa(32<<20)))
	c.expect("+OK\r\n")
	waitFor(t, "master reset the connection", func() bool { return fm.isGone(id) })
	start := time.Now()
	c.c.CloseWrite()
	waitConns(t, 0)
	if d := time.Since(start); d > timeoutDur()/2 {
		t.Fatalf("session ended %v after the client left, want at once on the failed RESET write", d)
	}
	if n := idleCount(p); n != 2 {
		t.Fatalf("%d idle connections, want only the 2 spares", n)
	}
}

func TestPoolStopDuringDrain(t *testing.T) {
	fm := newFakeMaster(t, "7.2.4")
	fm2 := newFakeMaster(t, "7.2.4")
	l, p := startPool(t, fm)
	timeoutms = 3000
	fm.set(func(f *fakeMaster) { f.resetMode = "hang" })
	c := dialPool(t, l)
	id := c.id()
	waitIdle(t, p, 2)
	c.c.Close()
	waitFor(t, "RESET sent", func() bool { return fm.resetsFor(id) == 1 })
	start := time.Now()
	setTestMaster(t, fm2.addr())
	waitConns(t, 0)
	if d := time.Since(start); d > time.Second {
		t.Fatalf("drain ran %v after the master changed", d)
	}
	waitFor(t, "backend closed", func() bool { return fm.isGone(id) })
	if !p.isClosed() || idleCount(p) != 0 {
		t.Fatalf("old pool: closed %v, %d idle", p.isClosed(), idleCount(p))
	}
}

func TestPoolClosedDuringSession(t *testing.T) {
	fm := newFakeMaster(t, "7.2.4")
	l, p := startPool(t, fm)
	c := dialPool(t, l)
	id := c.id()
	waitIdle(t, p, 2)
	p.close()
	c.c.Close()
	waitConns(t, 0)
	waitFor(t, "backend closed", func() bool { return fm.isGone(id) })
	noReset(t, fm, id)
	if n := idleCount(p); n != 0 {
		t.Fatalf("%d idle connections in a closed pool", n)
	}
}

func TestPoolGetFails(t *testing.T) {
	setPoolTimes(t, poolRetry, time.Hour, poolIdle)
	fm := newFakeMaster(t, "7.2.4")
	l, p := startPool(t, fm)
	logs := captureLog(t)
	fm.close()
	waitFor(t, "server closed spares", func() bool { return fm.isGone(2) && fm.isGone(3) })
	c := dialPool(t, l)
	if b, err := io.ReadAll(c.r); err != nil || len(b) != 0 {
		t.Fatalf("got %q, %v, want the client closed", b, err)
	}
	waitLog(t, logs, "=> "+fm.addr()+"] Can't establish connection")
	if n := idleCount(p); n != 0 {
		t.Fatalf("%d idle connections to a closed master", n)
	}
}

func sessionPair(t *testing.T, fm *fakeMaster, p *connPool, stop <-chan struct{}) (*tclient, chan struct{}) {
	t.Helper()
	l, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	c := dialPool(t, l)
	server, err := l.AcceptTCP()
	if err != nil {
		t.Fatal(err)
	}
	redis, err := net.Dial("tcp", fm.addr())
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		pooledSession(server, redis.(*net.TCPConn), p, stop)
	}()
	return c, done
}

func TestPoolDebugLogs(t *testing.T) {
	fm := newFakeMaster(t, "7.2.4")
	reset(t)
	logs := captureLog(t)
	*debug = true
	t.Cleanup(func() { *debug = false })
	p := &connPool{addr: resolve(t, fm.addr()), label: "Master", state: resetYes, done: make(chan struct{})}
	t.Cleanup(p.close)
	stop := make(chan struct{})
	c1, done1 := sessionPair(t, fm, p, stop)
	c1.id()
	c1.c.Close()
	<-done1
	c2, done2 := sessionPair(t, fm, p, stop)
	c2.write("PING\r\n")
	c2.expect("+PONG\r\n")
	c2.c.Close()
	<-done2
	for _, want := range []string{
		"=> " + fm.addr() + "] New pooled connection",
		"=> " + fm.addr() + "] Closing connection, backend back in pool",
		"=> " + fm.addr() + "] Closing connection\n",
	} {
		if !strings.Contains(logs.String(), want) {
			t.Fatalf("log lacks %q:\n%s", want, logs)
		}
	}
	if n := idleCount(p); n != 1 {
		t.Fatalf("%d idle, want the first backend back in the pool", n)
	}
}

func TestDrainChunkTainted(t *testing.T) {
	s := &session{}
	s.tainted.Store(true)
	if kept, err := s.drainChunk([]byte("+RESET\r\n")); kept || err != errDrainMix {
		t.Fatalf("tainted drain: kept %v, %v", kept, err)
	}
}

func TestPoolMasterChange(t *testing.T) {
	fm1 := newFakeMaster(t, "7.2.4")
	fm2 := newFakeMaster(t, "7.2.4")
	l, p1 := startPool(t, fm1)
	c1 := dialPool(t, l)
	c1.id()
	waitIdle(t, p1, 2)
	c2 := dialPool(t, l)
	id2 := c2.id()
	waitIdle(t, p1, 2)
	c1.c.Close()
	waitIdle(t, p1, 3)

	setTestMaster(t, fm2.addr())
	if _, err := c2.r.ReadByte(); err != io.EOF {
		t.Fatalf("active client read %v, want EOF", err)
	}
	waitFor(t, "every old backend closed", func() bool {
		for _, id := range fm1.ids() {
			if !fm1.isGone(id) {
				return false
			}
		}
		return true
	})
	if n := idleCount(p1); n != 0 || !p1.isClosed() || p1.supported() {
		t.Fatalf("old pool: %d idle, closed %v", n, p1.isClosed())
	}
	if n := fm1.resetsFor(id2); n != 0 {
		t.Fatalf("%d RESETs on a cut session", n)
	}
	p2 := currentPool()
	if p2 == p1 {
		t.Fatal("no new pool for the new master")
	}
	waitFor(t, "pooling on new master", p2.supported)
	waitIdle(t, p2, 2)
	time.Sleep(50 * time.Millisecond)
	if n := fm1.count(); n != 5 {
		t.Fatalf("%d connections to the old master, want 5", n)
	}
}

func TestPoolReaperKeepsFloor(t *testing.T) {
	setPoolTimes(t, poolRetry, 20*time.Millisecond, 150*time.Millisecond)
	fm := newFakeMaster(t, "7.2.4")
	l, p := startPool(t, fm)
	c1 := dialPool(t, l)
	id1 := c1.id()
	waitIdle(t, p, 2)
	c2 := dialPool(t, l)
	id2 := c2.id()
	waitIdle(t, p, 2)
	c1.c.Close()
	c2.c.Close()
	waitFor(t, "both backends returned", func() bool { return fm.resetsFor(id1) == 1 && fm.resetsFor(id2) == 1 })
	waitFor(t, "old spares reaped", func() bool {
		for _, id := range fm.ids()[1:] {
			if id != id1 && id != id2 && !fm.isGone(id) {
				return false
			}
		}
		return true
	})
	for i := 0; i < 20; i++ {
		if n := idleCount(p); n != 2 {
			t.Fatalf("%d idle connections, want the floor of 2", n)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if fm.isGone(id1) || fm.isGone(id2) {
		t.Fatal("reaper went below the floor")
	}
	if n := fm.count(); n != 5 {
		t.Fatalf("%d connections, want 5", n)
	}
}

func TestPoolReaperReplacesDead(t *testing.T) {
	setPoolTimes(t, poolRetry, 30*time.Millisecond, time.Hour)
	fm := newFakeMaster(t, "7.2.4")
	_, p := startPool(t, fm)
	fm.kill()
	waitFor(t, "dead spares replaced", func() bool { return fm.count() == 5 })
	waitIdle(t, p, 2)
	if !fm.isGone(2) || !fm.isGone(3) {
		t.Fatal("dead spares still open")
	}
	p.mu.Lock()
	idle := append([]idleConn(nil), p.idle...)
	p.mu.Unlock()
	for _, ic := range idle {
		if !alive(ic.c) {
			t.Fatal("dead connection left idle")
		}
	}
}

func TestPoolReaperRetriesFailedDial(t *testing.T) {
	setPoolTimes(t, poolRetry, 50*time.Millisecond, time.Hour)
	fm := newFakeMaster(t, "7.2.4")
	t.Cleanup(func() { *debug = false })
	poolServe(t)
	*debug = true
	setTestMaster(t, fm.addr())
	p := currentPool()
	waitFor(t, "pooling on", p.supported)
	waitIdle(t, p, 2)
	logs := captureLog(t)
	addr := fm.addr()
	fm.close()
	waitLog(t, logs, "Can't open spare connection to "+addr)
	time.Sleep(300 * time.Millisecond)
	if n := strings.Count(logs.String(), "Can't open spare connection"); n > 20 {
		t.Fatalf("%d failed dials in about 6 ticks", n)
	}
	if n := idleCount(p); n != 0 {
		t.Fatalf("%d idle connections to a closed master", n)
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Skipf("cannot reopen %s: %v", addr, err)
	}
	startFakeMaster(t, ln, "7.2.4")
	waitIdle(t, p, 2)
}

func TestPoolSkipsClosedIdle(t *testing.T) {
	setPoolTimes(t, poolRetry, time.Hour, poolIdle)
	fm := newFakeMaster(t, "7.2.4")
	l, p := startPool(t, fm)
	fm.kill()
	waitFor(t, "server closed spares", func() bool { return fm.isGone(2) && fm.isGone(3) })
	c := dialPool(t, l)
	if id := c.id(); id <= 3 {
		t.Fatalf("got backend %d closed by the server", id)
	}
	c.write(mb("PING"))
	c.expect("+PONG\r\n")
	waitIdle(t, p, 2)
	if n := fm.count(); n != 6 {
		t.Fatalf("%d connections, want 6", n)
	}
}

func TestPoolPutAfterClose(t *testing.T) {
	fm := newFakeMaster(t, "7.2.4")
	reset(t)
	p := &connPool{addr: resolve(t, fm.addr()), minIdle: 2, state: resetYes, done: make(chan struct{})}
	conn, err := net.Dial("tcp", fm.addr())
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "accepted", func() bool { return fm.count() == 1 })
	p.close()
	p.put(conn.(*net.TCPConn))
	if n := idleCount(p); n != 0 {
		t.Fatalf("%d idle connections in a closed pool", n)
	}
	waitFor(t, "returned connection closed", func() bool { return fm.isGone(1) })
	p.refill()
	time.Sleep(50 * time.Millisecond)
	if n := fm.count(); n != 1 {
		t.Fatalf("closed pool dialed %d spare connections", n-1)
	}
	p.dialing = 1
	p.dialSpare()
	waitFor(t, "late spare closed", func() bool { return fm.count() == 2 && fm.isGone(2) })
	if n := idleCount(p); n != 0 || p.dialing != 0 {
		t.Fatalf("%d idle, %d dialing", n, p.dialing)
	}
}

func TestAlive(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	pair := func() (*net.TCPConn, net.Conn) {
		c, err := net.Dial("tcp", l.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		s, err := l.Accept()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close(); s.Close() })
		return c.(*net.TCPConn), s
	}
	idle, _ := pair()
	if !alive(idle) {
		t.Fatal("idle connection reported dead")
	}
	data, s := pair()
	s.Write([]byte("+x\r\n"))
	waitFor(t, "data seen", func() bool { return !alive(data) })
	b := make([]byte, 4)
	if n, err := data.Read(b); n != 4 || err != nil {
		t.Fatalf("peek consumed data: %d %v", n, err)
	}
	closed, s2 := pair()
	s2.Close()
	waitFor(t, "close seen", func() bool { return !alive(closed) })
	mine, _ := pair()
	mine.Close()
	if alive(mine) {
		t.Fatal("closed connection reported alive")
	}
}

func TestPoolOldVersion(t *testing.T) {
	fm := newFakeMaster(t, "6.0.20")
	logs := captureLog(t)
	l := poolServe(t)
	setTestMaster(t, fm.addr())
	waitLog(t, logs, "Master "+fm.addr()+" runs redis_version 6.0.20, pooling off, RESET needs 6.2.0")
	p := currentPool()
	if p.supported() {
		t.Fatal("pooling on for 6.0.20")
	}
	c1 := dialPool(t, l)
	c1.write("PING\r\n")
	c1.expect("+PONG\r\n")
	id1 := c1.id()
	c1.c.Close()
	waitFor(t, "backend closed", func() bool { return fm.isGone(id1) })
	c2 := dialPool(t, l)
	if id := c2.id(); id == id1 {
		t.Fatal("backend reused without RESET support")
	}
	if n := fm.count(); n != 3 {
		t.Fatalf("%d connections, want detection plus one per client", n)
	}
	if n := fm.resetsFor(id1); n != 0 {
		t.Fatalf("%d RESETs sent", n)
	}
}

func TestPoolDetectFinal(t *testing.T) {
	cases := []struct {
		name string
		info string
		want string
	}{
		{"error reply", "-ERR unknown command 'INFO'\r\n", "version check failed, pooling off: ERR unknown command 'INFO'"},
		{"no version", bulk("# Server\r\nvalkey_version:8.1.0\r\n"), "version check failed, pooling off: no redis_version in INFO server"},
		{"not a string", "*1\r\n$1\r\nx\r\n", "no redis_version in INFO server"},
		{"bad version", bulk("redis_version:7.x\r\n"), "runs redis_version 7.x, pooling off: can't read version"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			setPoolTimes(t, 20*time.Millisecond, poolReap, poolIdle)
			fm := newFakeMaster(t, "7.2.4")
			fm.set(func(f *fakeMaster) { f.info = c.info })
			logs := captureLog(t)
			poolServe(t)
			setTestMaster(t, fm.addr())
			waitLog(t, logs, c.want)
			time.Sleep(200 * time.Millisecond)
			if n := fm.count(); n != 1 {
				t.Fatalf("%d detection attempts, want 1", n)
			}
			if currentPool().supported() {
				t.Fatal("pooling on")
			}
		})
	}
}

func TestPoolDetectAuth(t *testing.T) {
	cases := []struct {
		name      string
		redisPass string
		pass      string
		user      string
		srvUser   string
		srvPass   string
		want      [][]string
		on        bool
	}{
		{"redis password", "rp", "sp", "", "", "rp", [][]string{{"rp"}}, true},
		{"falls back to password", "", "sp", "", "", "sp", [][]string{{"sp"}}, true},
		{"with username", "rp", "sp", "u", "u", "rp", [][]string{{"u", "rp"}}, true},
		{"username fallback", "", "sp", "u", "u", "sp", [][]string{{"u", "sp"}}, true},
		{"no password", "", "", "u", "", "", nil, true},
		{"wrong password", "bad", "", "", "", "rp", [][]string{{"bad"}}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			setPoolTimes(t, 20*time.Millisecond, poolReap, poolIdle)
			fm := newFakeMaster(t, "7.2.4")
			fm.set(func(f *fakeMaster) { f.user, f.pass = c.srvUser, c.srvPass })
			logs := captureLog(t)
			poolServe(t)
			*redisPassword, *password, *username = c.redisPass, c.pass, c.user
			setTestMaster(t, fm.addr())
			if c.on {
				waitLog(t, logs, "runs redis_version 7.2.4, pooling on")
			} else {
				waitLog(t, logs, "version check failed, pooling off: WRONGPASS")
				time.Sleep(100 * time.Millisecond)
			}
			if got := fm.authList(); !reflect.DeepEqual(got, c.want) {
				t.Fatalf("AUTH calls %q, want %q", got, c.want)
			}
			if currentPool().supported() != c.on {
				t.Fatalf("pooling %v, want %v", !c.on, c.on)
			}
		})
	}
}

func TestPoolDetectRetry(t *testing.T) {
	setPoolTimes(t, 50*time.Millisecond, poolReap, poolIdle)
	addr, release := reserveAddr(t)
	logs := captureLog(t)
	l := poolServe(t)
	setTestMaster(t, addr)
	waitLog(t, logs, "[POOL] Master "+addr+" version check failed, retrying in 50ms")
	p := currentPool()
	if p.supported() {
		t.Fatal("pooling on without an answer")
	}
	release()
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Skipf("cannot reopen %s: %v", addr, err)
	}
	startFakeMaster(t, ln, "6.2.0")
	waitFor(t, "pooling on after retry", p.supported)
	waitLog(t, logs, "runs redis_version 6.2.0, pooling on")
	c := dialPool(t, l)
	c.do("PING")
}

func TestPoolDetectTransient(t *testing.T) {
	cases := []struct {
		name, cmd, reply string
	}{
		{"loading", "INFO", "-LOADING Redis is loading the dataset in memory\r\n"},
		{"busy", "INFO", "-BUSY Redis is busy running a script.\r\n"},
		{"masterdown", "INFO", "-MASTERDOWN Link with MASTER is down and replica-serve-stale-data is set to 'no'.\r\n"},
		{"tryagain", "INFO", "-TRYAGAIN Multiple keys request during rehashing of slot\r\n"},
		{"max clients", "INFO", "-ERR max number of clients reached\r\n"},
		{"max clients on auth", "AUTH", "-ERR max number of clients reached\r\n"},
		{"dropped on auth", "AUTH", ""},
		{"dropped on info", "INFO", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			setPoolTimes(t, 20*time.Millisecond, poolReap, poolIdle)
			fm := newFakeMaster(t, "7.2.4")
			fm.set(func(f *fakeMaster) {
				f.pass = "rp"
				f.queue[c.cmd] = []string{c.reply}
			})
			logs := captureLog(t)
			poolServe(t)
			*redisPassword = "rp"
			setTestMaster(t, fm.addr())
			p := currentPool()
			waitLog(t, logs, "[POOL] Master "+fm.addr()+" version check failed, retrying in 20ms: ")
			if c.reply != "" && !strings.Contains(logs.String(), "retrying in 20ms: "+strings.TrimSpace(c.reply[1:])) {
				t.Fatalf("retry log lacks the error reply:\n%s", logs)
			}
			waitLog(t, logs, "runs redis_version 7.2.4, pooling on")
			waitIdle(t, p, 2)
			if n := fm.count(); n != 4 {
				t.Fatalf("%d connections, want 2 version checks and 2 spares", n)
			}
			if strings.Contains(logs.String(), "pooling off") {
				t.Fatalf("pooling turned off by a passing error:\n%s", logs)
			}
		})
	}
}

func TestPoolDetectClosedDuringCheck(t *testing.T) {
	setPoolTimes(t, 20*time.Millisecond, poolReap, poolIdle)
	fm := newFakeMaster(t, "7.2.4")
	fm.set(func(f *fakeMaster) { f.hangInfo = true })
	logs := captureLog(t)
	poolServe(t)
	setTestMaster(t, fm.addr())
	p := currentPool()
	waitFor(t, "version check sent", func() bool { return strings.Contains(fm.received(1), "INFO") })
	p.close()
	waitFor(t, "version check gave up", func() bool { return fm.isGone(1) })
	time.Sleep(100 * time.Millisecond)
	if strings.Contains(logs.String(), "version check failed") || strings.Contains(logs.String(), "runs redis_version") {
		t.Fatalf("closed pool logged a version check result:\n%s", logs)
	}
	if n := fm.count(); n != 1 {
		t.Fatalf("%d connections, want the one version check", n)
	}
}

func TestPoolDetectStopsWhenClosed(t *testing.T) {
	setPoolTimes(t, 20*time.Millisecond, poolReap, poolIdle)
	addr, _ := reserveAddr(t)
	logs := captureLog(t)
	poolServe(t)
	setTestMaster(t, addr)
	waitLog(t, logs, "retrying")
	p := currentPool()
	p.close()
	time.Sleep(50 * time.Millisecond)
	n := strings.Count(logs.String(), "retrying")
	time.Sleep(200 * time.Millisecond)
	if m := strings.Count(logs.String(), "retrying"); m != n {
		t.Fatalf("detection kept retrying after close: %d then %d", n, m)
	}
}

func TestPoolOffKeepsOldPath(t *testing.T) {
	fm := newFakeMaster(t, "7.2.4")
	reset(t)
	l := startServe(t)
	setTestMaster(t, fm.addr())
	if currentPool() != nil {
		t.Fatal("pool created with pooling off")
	}
	c1 := dialPool(t, l)
	id1 := c1.id()
	c1.c.Close()
	waitFor(t, "backend closed", func() bool { return fm.isGone(id1) })
	if n := fm.count(); n != 1 {
		t.Fatalf("%d connections, want 1", n)
	}
}

func TestProcessPool(t *testing.T) {
	fm := newFakeMaster(t, "7.2.4")
	fm.set(func(f *fakeMaster) { f.pass = "rp" })
	s := newSentinel(t, fm.addr())
	c := startChild(t, "SENTINEL="+s.addr(), "CHECKMS=50", "POOL=true", "REDIS_PASSWORD=rp", "PASSWORD=sp")
	c.reply(t, "+PONG\r\n")
	dial := func() *tclient {
		conn, err := net.DialTimeout("tcp", c.listen, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		conn.SetDeadline(time.Now().Add(3 * time.Second))
		return &tclient{t: t, c: conn.(*net.TCPConn), r: bufio.NewReader(conn)}
	}
	id1 := 0
	waitFor(t, "a pooled session", func() bool {
		cl := dial()
		id1 = cl.id()
		time.Sleep(100 * time.Millisecond)
		cl.c.Close()
		time.Sleep(50 * time.Millisecond)
		return fm.resetsFor(id1) == 1
	})
	time.Sleep(100 * time.Millisecond)
	cl := dial()
	if id := cl.id(); id != id1 {
		t.Fatalf("backend %d, want %d", id, id1)
	}
	cl.c.Close()
	if got := fm.authList(); len(got) == 0 || !reflect.DeepEqual(got[0], []string{"rp"}) {
		t.Fatalf("AUTH calls %q", got)
	}
	c.stop(t)
	out := c.stdout.String() + c.stderr.String()
	if !strings.Contains(out, "[POOL] Master "+fm.addr()+" runs redis_version 7.2.4, pooling on") {
		t.Fatalf("output lacks the pool log:\n%s", out)
	}
}

func TestProcessPoolBadValue(t *testing.T) {
	code, out := runChild(t, "POOL=yes")
	if code == 0 || !strings.Contains(out, "invalid boolean value") {
		t.Fatalf("exit %d, output %q", code, out)
	}
}

func (p *connPool) wait() {
	p.wg.Wait()
}
