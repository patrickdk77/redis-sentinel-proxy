//go:build e2e

package main

import (
	"bufio"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
)

type e2eServer struct {
	name  string
	env   string
	reuse bool
}

var e2eServers = []e2eServer{
	{"valkey", "E2E_VALKEY", true},
	{"redis74", "E2E_REDIS74", true},
	{"redis60", "E2E_REDIS60", false},
}

func e2eEnv(t *testing.T, name string) string {
	t.Helper()
	v := os.Getenv(name)
	if v == "" {
		t.Skipf("%s not set", name)
	}
	return v
}

func eachServer(t *testing.T, fn func(t *testing.T, srv e2eServer, addr string)) {
	for _, srv := range e2eServers {
		t.Run(srv.name, func(t *testing.T) {
			fn(t, srv, e2eEnv(t, srv.env))
		})
	}
}

func startE2E(t *testing.T, addr string, reuse bool) (*net.TCPListener, *connPool) {
	t.Helper()
	s := newSentinel(t, addr)
	reset(t, s)
	timeoutms = 2000
	*pooling = true
	t.Cleanup(stopPooling)
	*redisPassword = e2eEnv(t, "E2E_PASSWORD")
	pollOK(t)
	p := currentPool()
	waitFor(t, "version check", func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.state != resetPending
	})
	if p.supported() != reuse {
		t.Fatalf("pooling %v, want %v", p.supported(), reuse)
	}
	if reuse {
		waitIdle(t, p, 2)
	}
	return startServe(t), p
}

func direct(t *testing.T, addr string) *tclient {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	c.SetDeadline(time.Now().Add(10 * time.Second))
	tc := &tclient{t: t, c: c.(*net.TCPConn), r: bufio.NewReader(c)}
	tc.ok("AUTH", e2eEnv(t, "E2E_PASSWORD"))
	return tc
}

func (c *tclient) ok(args ...string) {
	c.t.Helper()
	if got := c.do(args...); got != "OK" {
		c.t.Fatalf("%s: %#v", debugCmd(args), got)
	}
}

func (c *tclient) auth() {
	c.t.Helper()
	c.ok("AUTH", e2eEnv(c.t, "E2E_PASSWORD"))
}

func isErr(v interface{}, prefix string) bool {
	e, ok := v.(respError)
	return ok && strings.HasPrefix(string(e), prefix)
}

func TestE2EReuse(t *testing.T) {
	eachServer(t, func(t *testing.T, srv e2eServer, addr string) {
		reuse := srv.reuse
		l, p := startE2E(t, addr, reuse)
		c1 := dialPool(t, l)
		c1.auth()
		id1 := c1.id()
		if reuse {
			waitIdle(t, p, 2)
		}
		c1.c.Close()
		if reuse {
			waitIdle(t, p, 3)
		} else {
			time.Sleep(100 * time.Millisecond)
		}
		c2 := dialPool(t, l)
		c2.auth()
		id2 := c2.id()
		if (id1 == id2) != reuse {
			t.Fatalf("CLIENT ID %d then %d, reuse wanted %v", id1, id2, reuse)
		}
		t.Logf("CLIENT ID %d then %d", id1, id2)
	})
}

func TestE2ETrackingNotPooled(t *testing.T) {
	eachServer(t, func(t *testing.T, srv e2eServer, addr string) {
		if !srv.reuse {
			t.Skip("pooling is off on this server")
		}
		l, p := startE2E(t, addr, true)
		c1 := dialPool(t, l)
		c1.auth()
		id1 := c1.id()
		waitIdle(t, p, 2)
		c1.ok("CLIENT", "TRACKING", "ON")
		c1.do("GET", "e2e-tracked-key")
		c1.c.Close()
		waitConns(t, 0)
		if n := idleCount(p); n != 2 {
			t.Fatalf("%d idle connections, want only the 2 spares", n)
		}
		c2 := dialPool(t, l)
		c2.auth()
		if id2 := c2.id(); id2 == id1 {
			t.Fatalf("backend %d with tracking on handed to the next client", id1)
		}
	})
}

func TestE2EStateCleared(t *testing.T) {
	eachServer(t, func(t *testing.T, srv e2eServer, addr string) {
		reuse := srv.reuse
		l, p := startE2E(t, addr, reuse)
		key := fmt.Sprintf("rsp-e2e-%d", time.Now().UnixNano())
		c1 := dialPool(t, l)
		c1.ok("AUTH", e2eEnv(t, "E2E_ACL_USER"), e2eEnv(t, "E2E_ACL_PASS"))
		id1 := c1.id()
		if reuse {
			waitIdle(t, p, 2)
		}
		c1.ok("SELECT", "5")
		c1.ok("SET", key, "1")
		c1.ok("CLIENT", "SETNAME", "leaker")
		c1.ok("WATCH", key)
		c1.ok("MULTI")
		c1.c.Close()
		if reuse {
			waitIdle(t, p, 3)
		} else {
			time.Sleep(100 * time.Millisecond)
		}

		other := direct(t, addr)
		other.ok("SELECT", "5")
		other.ok("SET", key, "2")

		c2 := dialPool(t, l)
		if got := c2.do("PING"); !isErr(got, "NOAUTH") {
			t.Fatalf("PING without AUTH: %#v, want NOAUTH", got)
		}
		c2.auth()
		if id := c2.id(); (id == id1) != reuse {
			t.Fatalf("CLIENT ID %d after %d, reuse wanted %v", id, id1, reuse)
		}
		if got := c2.do("GET", key); got != nil {
			t.Fatalf("GET in db 0 found %#v, db not reset", got)
		}
		if got := c2.do("CLIENT", "GETNAME"); got != nil {
			t.Fatalf("CLIENT GETNAME %#v", got)
		}
		if info, ok := c2.do("CLIENT", "INFO").(string); ok {
			for _, want := range []string{" db=0 ", " name= ", " user=default "} {
				if !strings.Contains(info, want) {
					t.Fatalf("CLIENT INFO lacks %q: %s", want, info)
				}
			}
			if strings.Contains(info, " watch=") && !strings.Contains(info, " watch=0 ") {
				t.Fatalf("CLIENT INFO shows watched keys: %s", info)
			}
		}
		if got := c2.do("EXEC"); !isErr(got, "ERR EXEC without MULTI") {
			t.Fatalf("EXEC %#v, want no transaction", got)
		}
		c2.ok("MULTI")
		if got := c2.do("EXEC"); !isArray(got) {
			t.Fatalf("EXEC after MULTI %#v, a WATCH survived", got)
		}
		c2.do("SELECT", "5")
		c2.do("DEL", key)
	})
}

func isArray(v interface{}) bool {
	_, ok := v.([]interface{})
	return ok
}

func TestE2ENoLeak(t *testing.T) {
	eachServer(t, func(t *testing.T, srv e2eServer, addr string) {
		reuse := srv.reuse
		l, p := startE2E(t, addr, reuse)
		key := fmt.Sprintf("rsp-e2e-big-%d", time.Now().UnixNano())
		big := strings.Repeat("v", 1<<20)
		setup := direct(t, addr)
		setup.ok("SET", key, big)
		defer setup.do("DEL", key)

		t.Run("read then close", func(t *testing.T) {
			c1 := dialPool(t, l)
			c1.c.SetDeadline(time.Now().Add(10 * time.Second))
			c1.auth()
			id1 := c1.id()
			if reuse {
				waitIdle(t, p, 2)
			}
			c1.write(strings.Repeat(mb("GET", key), 20))
			for i := 0; i < 20; i++ {
				if got, err := readReply(c1.r); err != nil || got != big {
					t.Fatalf("GET %d: %d bytes, %v", i, len(fmt.Sprint(got)), err)
				}
			}
			c1.c.Close()
			waitConns(t, 0)
			c2 := dialPool(t, l)
			c2.auth()
			id2 := c2.id()
			t.Logf("CLIENT ID %d then %d", id1, id2)
			if (id2 == id1) != reuse {
				t.Fatalf("CLIENT ID %d after %d, reuse wanted %v", id2, id1, reuse)
			}
			c2.write(mb("PING"))
			c2.expect("+PONG\r\n")
			c2.quiet()
			c2.c.Close()
			waitConns(t, 0)
		})
		t.Run("close before reading", func(t *testing.T) {
			c1 := dialPool(t, l)
			c1.auth()
			id1 := c1.id()
			c1.write(strings.Repeat(mb("GET", key), 20))
			c1.c.Close()
			waitConns(t, 0)
			c2 := dialPool(t, l)
			c2.auth()
			id2 := c2.id()
			t.Logf("CLIENT ID %d then %d", id1, id2)
			if id2 == id1 {
				t.Fatalf("CLIENT ID %d reused after the client left with replies due", id2)
			}
			c2.write(mb("PING"))
			c2.expect("+PONG\r\n")
			c2.quiet()
		})
	})
}

func clientFields(c *tclient, id int) map[string]string {
	c.t.Helper()
	text, ok := c.do("CLIENT", "INFO").(string)
	if !ok {
		list, _ := c.do("CLIENT", "LIST").(string)
		for _, line := range strings.Split(list, "\n") {
			if strings.HasPrefix(line, fmt.Sprintf("id=%d ", id)) {
				text = line
			}
		}
	}
	m := map[string]string{}
	for _, f := range strings.Fields(text) {
		k, v, _ := strings.Cut(f, "=")
		m[k] = v
	}
	return m
}

func show(v interface{}) string {
	switch x := v.(type) {
	case respError:
		return "-" + string(x)
	case nil:
		return "nil"
	}
	return fmt.Sprint(v)
}

func TestE2EResetFacts(t *testing.T) {
	eachServer(t, func(t *testing.T, srv e2eServer, addr string) {
		if !srv.reuse {
			startE2E(t, addr, false)
			c := direct(t, addr)
			if got := c.do("RESET"); !isErr(got, "ERR unknown command") {
				t.Fatalf("RESET on %s: %s, want unknown command", srv.name, show(got))
			}
			return
		}
		valkey := srv.name == "valkey"
		user := e2eEnv(t, "E2E_ACL_USER")
		c := direct(t, addr)
		c.ok("AUTH", user, e2eEnv(t, "E2E_ACL_PASS"))
		id := c.id()
		c.ok("CLIENT", "SETNAME", "n1")
		c.ok("CLIENT", "SETINFO", "lib-name", "L1")
		c.ok("CLIENT", "SETINFO", "lib-ver", "9.9")
		c.ok("CLIENT", "NO-EVICT", "on")
		c.ok("CLIENT", "NO-TOUCH", "on")
		if valkey {
			c.ok("CLIENT", "CAPA", "redirect")
		}
		c.ok("SELECT", "5")
		c.ok("WATCH", "k")
		before := clientFields(c, id)
		check := func(when string, f map[string]string, want map[string]string) {
			t.Helper()
			for k, v := range want {
				if f[k] != v {
					t.Errorf("%s RESET: %s=%q, want %q (CLIENT INFO %v)", when, k, f[k], v, f)
				}
			}
		}
		check("before", before, map[string]string{"db": "5", "name": "n1", "lib-name": "L1", "lib-ver": "9.9", "watch": "1", "user": user})
		if !strings.Contains(before["flags"], "e") || !strings.Contains(before["flags"], "T") {
			t.Fatalf("before RESET: flags %q lack NO-EVICT and NO-TOUCH", before["flags"])
		}
		if valkey && !strings.Contains(before["capa"], "r") {
			t.Fatalf("before RESET: capa %q lacks redirect", before["capa"])
		}
		c.ok("MULTI")
		if got := c.do("RESET"); got != "RESET" {
			t.Fatalf("RESET inside MULTI: %s", show(got))
		}
		if got := c.do("PING"); !isErr(got, "NOAUTH") {
			t.Fatalf("PING after RESET: %s, want NOAUTH", show(got))
		}
		c.auth()
		if got := c.id(); got != id {
			t.Fatalf("CLIENT ID %d after RESET, want %d", got, id)
		}
		after := clientFields(c, id)
		check("after", after, map[string]string{"db": "0", "name": "", "lib-name": "L1", "lib-ver": "9.9", "watch": "0", "user": "default"})
		if strings.ContainsAny(after["flags"], "eT") {
			t.Errorf("after RESET: flags %q still show NO-EVICT or NO-TOUCH", after["flags"])
		}
		if valkey && after["capa"] != before["capa"] {
			t.Errorf("after RESET: capa %q, want %q kept", after["capa"], before["capa"])
		}
		if got := c.do("EXEC"); !isErr(got, "ERR EXEC without MULTI") {
			t.Errorf("EXEC after RESET: %s, want no transaction", show(got))
		}
	})
}

func docker(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("docker", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func waitLong(t *testing.T, what string, within time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(within)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %v waiting for %s", within, what)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func dialAuth(t *testing.T, addr, pass string) *tclient {
	t.Helper()
	var conn net.Conn
	waitLong(t, addr+" accepting", 20*time.Second, func() bool {
		c, err := net.DialTimeout("tcp", addr, time.Second)
		if err != nil {
			return false
		}
		conn = c
		return true
	})
	t.Cleanup(func() { conn.Close() })
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	c := &tclient{t: t, c: conn.(*net.TCPConn), r: bufio.NewReader(conn)}
	c.ok("AUTH", pass)
	return c
}

func infoField(c *tclient, section, key string) string {
	c.t.Helper()
	text, _ := c.do("INFO", section).(string)
	for _, line := range strings.Split(text, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), key+":"); ok {
			return v
		}
	}
	return ""
}

func TestE2EReplicas(t *testing.T) {
	image := e2eEnv(t, "E2E_REPLICA_IMAGE")
	pass := fmt.Sprintf("%016x", rand.Uint64())
	prefix := fmt.Sprintf("rsp-e2e-%08x-", rand.Uint32())
	var names []string
	t.Cleanup(func() {
		if len(names) > 0 {
			out, err := exec.Command("docker", append([]string{"rm", "-f", "-v"}, names...)...).CombinedOutput()
			if err != nil {
				t.Errorf("docker rm: %v\n%s", err, out)
			}
		}
	})
	start := func(role string, args ...string) (string, string) {
		name := prefix + role
		names = append(names, name)
		docker(t, append([]string{"run", "-d", "--pull", "never", "--name", name, image}, args...)...)
		ip := docker(t, "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", name)
		if net.ParseIP(ip) == nil {
			t.Fatalf("container %s address %q", name, ip)
		}
		return name, ip
	}
	server := []string{"valkey-server", "--requirepass", pass, "--masterauth", pass, "--save", "", "--appendonly", "no"}
	_, mip := start("master", server...)
	master := net.JoinHostPort(mip, "6379")
	dialAuth(t, master, pass)
	replica := append(append([]string(nil), server...), "--replicaof", mip, "6379")
	nameA, ipA := start("replica-a", replica...)
	nameB, ipB := start("replica-b", replica...)
	keyA, keyB := net.JoinHostPort(ipA, "6379"), net.JoinHostPort(ipB, "6379")
	mc := dialAuth(t, master, pass)
	waitLong(t, "two online replicas", 30*time.Second, func() bool {
		text, _ := mc.do("INFO", "replication").(string)
		return strings.Contains(text, "connected_slaves:2") && strings.Count(text, "state=online") == 2
	})
	runID := map[string]string{}
	for _, key := range []string{keyA, keyB} {
		runID[infoField(dialAuth(t, key, pass), "server", "run_id")] = key
	}
	conf := strings.Join([]string{
		"port 26379",
		"protected-mode no",
		"sentinel monitor mymaster " + mip + " 6379 1",
		"sentinel auth-pass mymaster " + pass,
		"sentinel down-after-milliseconds mymaster 1000",
	}, "\n")
	_, sip := start("sentinel", "sh", "-c", "printf '%s\\n' \"$0\" > /tmp/sentinel.conf && exec valkey-sentinel /tmp/sentinel.conf", conf)

	replicaReset(t)
	*sentinelAddr = net.JoinHostPort(sip, "26379")
	timeoutms = 2000
	*redisPassword = pass
	replicaPooling(t)
	waitLong(t, "master from the sentinel", 20*time.Second, func() bool { return getMasterAddr() == nil })
	if cur() != master {
		t.Fatalf("master %s, want %s", cur(), master)
	}
	waitLong(t, "both replicas healthy", 30*time.Second, func() bool {
		return refreshReplicas() == nil && len(replicaKeys()) == 2
	})
	wantKeys(t, keyA, keyB)
	for _, key := range []string{keyA, keyB} {
		p := target(t, key).pool
		waitFor(t, "replica pooling on", p.supported)
		waitIdle(t, p, 2)
	}
	l := startReplicaServe(t)

	type visit struct {
		key string
		id  int
	}
	read := func() (*tclient, visit) {
		t.Helper()
		c := dialPool(t, l)
		c.c.SetDeadline(time.Now().Add(10 * time.Second))
		c.ok("AUTH", pass)
		if role := infoField(c, "replication", "role"); role != "slave" {
			t.Fatalf("read client reached role %q", role)
		}
		key := runID[infoField(c, "server", "run_id")]
		if key == "" {
			t.Fatal("read client reached an unknown run_id")
		}
		return c, visit{key: key, id: c.id()}
	}
	ids := map[string][]int{}
	for i := 0; i < 30; i++ {
		c, v := read()
		ids[v.key] = append(ids[v.key], v.id)
		c.c.Close()
		waitConns(t, 0)
	}
	if len(ids[keyA]) == 0 || len(ids[keyB]) == 0 {
		t.Fatalf("clients per replica %v, want both used", ids)
	}
	reused := false
	for key, list := range ids {
		for _, id := range list {
			if id != list[0] {
				t.Fatalf("replica %s gave CLIENT IDs %v, want one pooled backend", key, list)
			}
		}
		reused = reused || len(list) > 1
	}
	if !reused {
		t.Fatalf("no replica served two clients: %v", ids)
	}
	t.Logf("CLIENT IDs per replica %v", ids)

	held := map[string]*tclient{}
	waitLong(t, "a held client on each replica", 20*time.Second, func() bool {
		c, v := read()
		if held[v.key] == nil {
			held[v.key] = c
		} else {
			c.c.Close()
		}
		return len(held) == 2
	})
	paused := map[string]bool{}
	t.Cleanup(func() {
		for name := range paused {
			if out, err := exec.Command("docker", "unpause", name).CombinedOutput(); err != nil {
				t.Errorf("docker unpause %s: %v\n%s", name, err, out)
			}
		}
	})
	pause := func(name string) {
		docker(t, "pause", name)
		paused[name] = true
	}
	cut := func(c *tclient, which string) {
		t.Helper()
		c.c.SetDeadline(time.Now().Add(10 * time.Second))
		if _, err := c.r.ReadByte(); err != io.EOF {
			t.Fatalf("session to paused replica %s read %v, want EOF from the proxy", which, err)
		}
	}
	stopA := target(t, keyA)
	pause(nameA)
	waitLong(t, "replica a removed", 20*time.Second, func() bool {
		return refreshReplicas() == nil && len(replicaKeys()) == 1
	})
	wantKeys(t, keyB)
	if !isClosed(stopA.stop) || !stopA.pool.isClosed() {
		t.Fatal("removed replica a kept its stop channel or pool open")
	}
	cut(held[keyA], "a")
	if got := held[keyB].do("PING"); got != "PONG" {
		t.Fatalf("session to the other replica: PING %#v", got)
	}
	for i := 0; i < 10; i++ {
		c, v := read()
		if v.key != keyB {
			t.Fatalf("client reached %s after it was paused", v.key)
		}
		c.c.Close()
	}

	stopB := target(t, keyB)
	pause(nameB)
	waitLong(t, "replica b removed", 20*time.Second, func() bool {
		return refreshReplicas() == nil && len(replicaKeys()) == 0
	})
	if !isClosed(stopB.stop) || !stopB.pool.isClosed() {
		t.Fatal("removed replica b kept its stop channel or pool open")
	}
	cut(held[keyB], "b")
	for i := 0; i < 5; i++ {
		c := dialPool(t, l)
		c.ok("AUTH", pass)
		if role := infoField(c, "replication", "role"); role != "master" {
			t.Fatalf("with no replicas, client reached role %q", role)
		}
		c.c.Close()
	}
	for _, name := range []string{nameA, nameB} {
		docker(t, "unpause", name)
		delete(paused, name)
	}
}

func randomCmds(r *rand.Rand, keys []string) [][]string {
	var cmds [][]string
	n := 1 + r.IntN(8)
	for i := 0; i < n; i++ {
		k := keys[r.IntN(len(keys))]
		op := r.IntN(8)
		if op == 6 && i < n-1 {
			op = 7
		}
		switch op {
		case 0:
			cmds = append(cmds, []string{"GET", k})
		case 1:
			cmds = append(cmds, []string{"SET", k, strings.Repeat(string(rune('a'+r.IntN(26))), 1+r.IntN(512<<10))})
		case 2:
			cmds = append(cmds, []string{"SELECT", strconv.Itoa(r.IntN(16))})
		case 3:
			cmds = append(cmds, []string{"CLIENT", "SETNAME", fmt.Sprintf("n%d", r.IntN(1000))})
		case 4:
			cmds = append(cmds, []string{"MULTI"}, []string{"SET", k, "m"}, []string{"EXEC"})
		case 5:
			cmds = append(cmds, []string{"WATCH", k})
		case 6:
			cmds = append(cmds, []string{"MULTI"})
		default:
			cmds = append(cmds, []string{"PING"})
		}
	}
	return cmds
}

func readReplies(c *tclient, n int, what string) {
	c.t.Helper()
	for i := 0; i < n; i++ {
		if _, err := readReply(c.r); err != nil {
			c.t.Fatalf("%s: reply %d of %d: %v", what, i+1, n, err)
		}
	}
}

func sendAll(c *tclient, cmds [][]string) {
	c.t.Helper()
	var b strings.Builder
	for _, cmd := range cmds {
		b.WriteString(mb(cmd...))
	}
	c.write(b.String())
}

func randomClient(t *testing.T, r *rand.Rand, l *net.TCPListener, keys []string, pass string) (string, int) {
	t.Helper()
	c := dialPool(t, l)
	c.c.SetDeadline(time.Now().Add(10 * time.Second))
	c.auth()
	id := c.id()
	cmds := randomCmds(r, keys)
	mode := []string{"read", "read", "batches", "half-close", "mid-pipeline", "before-reading", "subscribe"}[r.IntN(7)]
	switch mode {
	case "read":
		sendAll(c, cmds)
		readReplies(c, len(cmds), mode)
	case "batches":
		for len(cmds) > 0 {
			k := 1 + r.IntN(len(cmds))
			sendAll(c, cmds[:k])
			readReplies(c, k, mode)
			cmds = cmds[k:]
		}
	case "half-close":
		sendAll(c, cmds)
		c.c.CloseWrite()
		if _, err := io.Copy(io.Discard, c.r); err != nil {
			t.Fatalf("half-close: read %v, want EOF", err)
		}
	case "mid-pipeline":
		sendAll(c, cmds)
		c.write("*2\r\n$3\r\nGET\r\n")
	case "before-reading":
		sendAll(c, cmds)
	case "subscribe":
		sendAll(c, append(cmds, []string{"DISCARD"}))
		readReplies(c, len(cmds)+1, mode)
		c.write(mb("SUBSCRIBE", "rsp-e2e-ch"))
		if r.IntN(2) == 0 {
			readReplies(c, 1, mode)
		}
	}
	c.c.Close()
	return mode, id
}

func probeClean(t *testing.T, l *net.TCPListener, pass, after string) int {
	t.Helper()
	c := dialPool(t, l)
	c.c.SetDeadline(time.Now().Add(10 * time.Second))
	if got := c.do("PING"); !isErr(got, "NOAUTH") {
		t.Fatalf("after %s: PING before AUTH gave %s, want NOAUTH", after, show(got))
	}
	c.ok("AUTH", pass)
	id := c.id()
	info, _ := c.do("CLIENT", "INFO").(string)
	if !strings.Contains(info, " db=0 ") || !strings.Contains(info, " name= ") {
		t.Fatalf("after %s: CLIENT INFO %q, want db=0 and no name", after, info)
	}
	c.write(mb("PING"))
	c.expect("+PONG\r\n")
	c.quiet()
	c.c.Close()
	waitConns(t, 0)
	return id
}

func TestE2ERandomLeak(t *testing.T) {
	eachServer(t, func(t *testing.T, srv e2eServer, addr string) {
		if !srv.reuse {
			t.Skip("no pooling on this server")
		}
		seed := testSeed(t)
		r := rand.New(rand.NewPCG(seed, 3))
		l, _ := startE2E(t, addr, true)
		pass := e2eEnv(t, "E2E_PASSWORD")
		var keys []string
		for i := 0; i < 5; i++ {
			keys = append(keys, fmt.Sprintf("rsp-e2e-rand-%d-%d", seed, i))
		}
		defer func() {
			c := direct(t, addr)
			for db := 0; db < 16; db++ {
				c.do("SELECT", strconv.Itoa(db))
				c.do(append([]string{"DEL"}, keys...)...)
			}
		}()
		const iterations = 200
		modes := map[string]int{}
		same := map[string]int{}
		for i := 0; i < iterations; i++ {
			mode, id := randomClient(t, r, l, keys, pass)
			waitConns(t, 0)
			modes[mode]++
			if probeClean(t, l, pass, fmt.Sprintf("iteration %d (%s)", i, mode)) == id {
				same[mode]++
			}
		}
		t.Logf("seed %d: clients per ending %v, probe got the client's backend %v", seed, modes, same)
		for _, m := range []string{"read", "batches"} {
			if same[m] != modes[m] {
				t.Errorf("probe got the backend after %d of %d %s clients, want all", same[m], modes[m], m)
			}
		}
		for _, m := range []string{"mid-pipeline", "subscribe"} {
			if same[m] != 0 {
				t.Errorf("backend reused after %d %s clients", same[m], m)
			}
		}
	})
}
