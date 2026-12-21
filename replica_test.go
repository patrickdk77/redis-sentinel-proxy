package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func clearReplicas() {
	replicaMu.Lock()
	old := replicaSet
	replicaSet = map[string]*replicaTarget{}
	replicaMu.Unlock()
	for _, rt := range old {
		close(rt.stop)
		if rt.pool != nil {
			rt.pool.close()
			rt.pool.wait()
		}
	}
}

func replicaReset(t *testing.T, sentinels ...*fakeSentinel) {
	t.Helper()
	reset(t, sentinels...)
	clearReplicas()
	t.Cleanup(clearReplicas)
}

func startReplicaServe(t *testing.T) *net.TCPListener {
	t.Helper()
	l, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		serveReplicas(l)
		close(done)
	}()
	t.Cleanup(func() {
		l.Close()
		<-done
		deadline := time.Now().Add(3 * time.Second)
		for activeConns.Load() != 0 && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
	})
	return l
}

func okReplica(addr string) fakeReplica {
	return replicaWith(addr, "", "ok")
}

func replicaWith(addr, flags, link string) fakeReplica {
	h, p, _ := net.SplitHostPort(addr)
	return fakeReplica{ip: h, port: p, flags: flags, link: link}
}

func listReplicas(s *fakeSentinel, rs ...fakeReplica) {
	s.set(func(f *sstate) { f.replicas = rs })
}

func replicaKeys() []string {
	replicaMu.Lock()
	defer replicaMu.Unlock()
	var keys []string
	for k := range replicaSet {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func wantKeys(t *testing.T, want ...string) {
	t.Helper()
	slices.Sort(want)
	if got := replicaKeys(); !slices.Equal(got, want) {
		t.Fatalf("replicas %v, want %v", got, want)
	}
}

func target(t *testing.T, key string) *replicaTarget {
	t.Helper()
	replicaMu.Lock()
	defer replicaMu.Unlock()
	rt := replicaSet[key]
	if rt == nil {
		t.Fatalf("no replica %s", key)
	}
	return rt
}

func refreshOK(t *testing.T) {
	t.Helper()
	if err := refreshReplicas(); err != nil {
		t.Fatalf("refreshReplicas: %v", err)
	}
}

func asks(s *fakeSentinel) []string {
	var out []string
	s.set(func(f *sstate) { out = append(out, f.replicaAsks...) })
	return out
}

func readOnce(t *testing.T, l *net.TCPListener) string {
	t.Helper()
	c := dialProxy(t, l)
	defer c.Close()
	got, _ := ping(c)
	return got
}

func tally(t *testing.T, l *net.TCPListener, n int) map[string]int {
	t.Helper()
	seen := map[string]int{}
	for i := 0; i < n; i++ {
		seen[readOnce(t, l)]++
	}
	return seen
}

func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func versionOf(c *tclient) string {
	c.t.Helper()
	text, _ := c.do("INFO").(string)
	for _, line := range strings.Split(text, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "redis_version:"); ok {
			return v
		}
	}
	c.t.Fatalf("INFO reply %q", text)
	return ""
}

func replicaPooling(t *testing.T) {
	*pooling = true
	t.Cleanup(stopPooling)
}

func TestReplicaSpread(t *testing.T) {
	r1, r2 := newRedisReply(t, "+R1\r\n"), newRedisReply(t, "+R2\r\n")
	m := newRedisReply(t, "+M\r\n")
	s := newSentinel(t, m.addr())
	listReplicas(s, okReplica(r1.addr()), okReplica(r2.addr()))
	replicaReset(t, s)
	setTestMaster(t, m.addr())
	refreshOK(t)
	wantKeys(t, r1.addr(), r2.addr())
	l := startReplicaServe(t)
	seen := tally(t, l, 40)
	if seen["+R1\r\n"] == 0 || seen["+R2\r\n"] == 0 || len(seen) != 2 {
		t.Fatalf("40 clients reached %v, want both replicas only", seen)
	}
}

func TestReplicaHealth(t *testing.T) {
	r1, r2 := newRedisReply(t, "+R1\r\n"), newRedisReply(t, "+R2\r\n")
	h2, p2, _ := net.SplitHostPort(r2.addr())
	cases := []struct {
		name    string
		entry   fakeReplica
		healthy bool
	}{
		{"healthy", okReplica(r2.addr()), true},
		{"s_down", replicaWith(r2.addr(), ",s_down", "ok"), false},
		{"o_down", replicaWith(r2.addr(), ",o_down", "ok"), false},
		{"disconnected", replicaWith(r2.addr(), ",disconnected", "ok"), false},
		{"s_down and disconnected", replicaWith(r2.addr(), ",s_down,disconnected", "ok"), false},
		{"other flag", replicaWith(r2.addr(), ",promoted", "ok"), true},
		{"link err", replicaWith(r2.addr(), "", "err"), false},
		{"link missing", replicaWith(r2.addr(), "", ""), false},
		{"link upper case", replicaWith(r2.addr(), "", "OK"), false},
		{"port not a number", fakeReplica{ip: h2, port: "x", link: "ok"}, false},
		{"port out of range", fakeReplica{ip: h2, port: "70000", link: "ok"}, false},
		{"port missing", fakeReplica{ip: h2, link: "ok"}, false},
		{"ip missing", fakeReplica{port: p2, link: "ok"}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m := newRedisReply(t, "+M\r\n")
			s := newSentinel(t, m.addr())
			listReplicas(s, okReplica(r1.addr()), c.entry)
			replicaReset(t, s)
			setTestMaster(t, m.addr())
			refreshOK(t)
			want := []string{r1.addr()}
			if c.healthy {
				want = append(want, r2.addr())
			}
			wantKeys(t, want...)
			l := startReplicaServe(t)
			seen := tally(t, l, 20)
			if seen["+M\r\n"] != 0 || seen["+R1\r\n"]+seen["+R2\r\n"] != 20 {
				t.Fatalf("clients reached %v", seen)
			}
			if !c.healthy && seen["+R1\r\n"] != 20 {
				t.Fatalf("clients reached %v, want only R1", seen)
			}
		})
	}
}

func TestReplicaSlavesFallback(t *testing.T) {
	r1, r2 := newRedis(t), newRedis(t)
	s1 := newSentinel(t, r1.addr())
	listReplicas(s1, okReplica(r1.addr()))
	replicaReset(t, s1)
	refreshOK(t)
	wantKeys(t, r1.addr())
	if got := asks(s1); !reflect.DeepEqual(got, []string{"replicas"}) {
		t.Fatalf("asked %v, want only REPLICAS", got)
	}

	s2 := newSentinel(t, r1.addr())
	s2.set(func(f *sstate) { f.replicasErr = true })
	listReplicas(s2, okReplica(r2.addr()))
	*sentinelAddr = s2.addr()
	refreshOK(t)
	wantKeys(t, r2.addr())
	if got := asks(s2); !reflect.DeepEqual(got, []string{"replicas", "slaves"}) {
		t.Fatalf("asked %v, want REPLICAS then SLAVES", got)
	}

	s3 := newSentinel(t, r1.addr())
	s3.set(func(f *sstate) { f.replicasErr, f.slavesErr = true, true })
	listReplicas(s3, okReplica(r2.addr()))
	*sentinelAddr = s3.addr() + "," + s1.addr()
	refreshOK(t)
	wantKeys(t, r1.addr())
	if got := asks(s3); !reflect.DeepEqual(got, []string{"replicas", "slaves"}) {
		t.Fatalf("asked %v, want REPLICAS then SLAVES", got)
	}
}

func TestReplicaFirstSentinelWins(t *testing.T) {
	modes(t, testReplicaFirstSentinelWins)
}

func testReplicaFirstSentinelWins(t *testing.T) {
	r1, r2, r3 := newRedis(t), newRedis(t), newRedis(t)
	s1 := newSentinel(t, r1.addr())
	s2 := newSentinel(t, r1.addr())
	s3 := newSentinel(t, r1.addr())
	listReplicas(s1, okReplica(r1.addr()))
	listReplicas(s2, okReplica(r2.addr()))
	listReplicas(s3, okReplica(r2.addr()), okReplica(r3.addr()))
	replicaReset(t, s1, s2, s3)
	refreshOK(t)
	wantKeys(t, r1.addr())
	if n := len(asks(s2)) + len(asks(s3)); n != 0 {
		t.Fatalf("later sentinels asked %d times", n)
	}
	*sentinelAddr = deadAddr(t) + "," + s2.addr() + "," + s1.addr() + "," + s3.addr()
	refreshOK(t)
	wantKeys(t, r2.addr())
}

func TestReplicaRefreshNoAnswer(t *testing.T) {
	cases := []struct {
		name string
		fail func(s *fakeSentinel)
	}{
		{"unreachable", func(s *fakeSentinel) { s.close() }},
		{"error replies", func(s *fakeSentinel) {
			s.set(func(f *sstate) { f.replicasErr, f.slavesErr = true, true })
		}},
		{"nil reply", func(s *fakeSentinel) { s.set(func(f *sstate) { f.replicasRaw = "*-1\r\n" }) }},
		{"not an array", func(s *fakeSentinel) { s.set(func(f *sstate) { f.replicasRaw = "+OK\r\n" }) }},
		{"truncated", func(s *fakeSentinel) { s.set(func(f *sstate) { f.replicasRaw = "*2\r\n*2\r\n" }) }},
		{"dropped on slaves", func(s *fakeSentinel) {
			s.set(func(f *sstate) { f.replicasErr, f.dropSlaves = true, true })
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r1, r2 := newRedisReply(t, "+R1\r\n"), newRedisReply(t, "+R2\r\n")
			m := newRedisReply(t, "+M\r\n")
			s := newSentinel(t, m.addr())
			listReplicas(s, okReplica(r1.addr()), okReplica(r2.addr()))
			replicaReset(t, s)
			timeoutms = 200
			setTestMaster(t, m.addr())
			refreshOK(t)
			stop1, stop2 := target(t, r1.addr()).stop, target(t, r2.addr()).stop
			logs := captureLog(t)
			c.fail(s)
			pollReplicas()
			waitLog(t, logs, "[REPLICA] Error polling for replicas: No Sentinels returned a valid replica list.")
			wantKeys(t, r1.addr(), r2.addr())
			if isClosed(stop1) || isClosed(stop2) {
				t.Fatal("a failed refresh cut replica sessions")
			}
			if strings.Contains(logs.String(), "removed") {
				t.Fatalf("a failed refresh removed replicas:\n%s", logs)
			}
			l := startReplicaServe(t)
			if seen := tally(t, l, 20); seen["+M\r\n"] != 0 {
				t.Fatalf("clients reached %v after a failed refresh", seen)
			}
		})
	}
}

func TestReplicaRemovalCutsPlainSessions(t *testing.T) {
	r1, r2 := newRedisReply(t, "+R1\r\n"), newRedisReply(t, "+R2\r\n")
	m := newRedisReply(t, "+M\r\n")
	s := newSentinel(t, m.addr())
	listReplicas(s, okReplica(r1.addr()))
	replicaReset(t, s)
	logs := captureLog(t)
	setTestMaster(t, m.addr())
	refreshOK(t)
	waitLog(t, logs, "[REPLICA] Replica "+r1.addr()+" added")
	l := startReplicaServe(t)
	c := dialProxy(t, l)
	if got, err := ping(c); got != "+R1\r\n" {
		t.Fatalf("ping %q, %v", got, err)
	}
	keep := dialProxy(t, l)
	if got, err := ping(keep); got != "+R1\r\n" {
		t.Fatalf("ping %q, %v", got, err)
	}
	listReplicas(s, okReplica(r2.addr()))
	refreshOK(t)
	waitLog(t, logs, "[REPLICA] Replica "+r1.addr()+" removed: no longer listed")
	waitLog(t, logs, "[REPLICA] Replica "+r2.addr()+" added")
	for _, cl := range []net.Conn{c, keep} {
		if b, err := io.ReadAll(cl); err != nil || len(b) != 0 {
			t.Fatalf("session to a removed replica: read %q, %v, want EOF", b, err)
		}
	}
	waitConns(t, 0)
	if seen := tally(t, l, 10); seen["+R2\r\n"] != 10 {
		t.Fatalf("clients reached %v, want only R2", seen)
	}
}

func TestReplicaRemovalCutsPooledSessions(t *testing.T) {
	fm1, fm2 := newFakeMaster(t, "7.2.4"), newFakeMaster(t, "7.4.0")
	m := newRedisReply(t, "+M\r\n")
	s := newSentinel(t, m.addr())
	listReplicas(s, okReplica(fm1.addr()))
	replicaReset(t, s)
	replicaPooling(t)
	logs := captureLog(t)
	setTestMaster(t, m.addr())
	refreshOK(t)
	p1 := target(t, fm1.addr()).pool
	waitFor(t, "replica pooling on", p1.supported)
	waitIdle(t, p1, 2)
	l := startReplicaServe(t)
	c := dialPool(t, l)
	id := c.id()
	if v := versionOf(c); v != "7.2.4" {
		t.Fatalf("client reached version %s", v)
	}
	waitIdle(t, p1, 2)

	listReplicas(s, replicaWith(fm1.addr(), ",s_down", "ok"), okReplica(fm2.addr()))
	refreshOK(t)
	waitLog(t, logs, "[REPLICA] Replica "+fm1.addr()+" removed: flags slave,s_down")
	if _, err := c.r.ReadByte(); err != io.EOF {
		t.Fatalf("active client read %v, want EOF", err)
	}
	waitFor(t, "every replica connection closed", func() bool {
		for _, i := range fm1.ids() {
			if !fm1.isGone(i) {
				return false
			}
		}
		return true
	})
	if n := idleCount(p1); n != 0 || !p1.isClosed() {
		t.Fatalf("removed replica pool: %d idle, closed %v", n, p1.isClosed())
	}
	if n := fm1.resetsFor(id); n != 0 {
		t.Fatalf("%d RESETs on a cut session", n)
	}
	before := fm1.count()
	p2 := target(t, fm2.addr()).pool
	waitFor(t, "second replica pooling on", p2.supported)
	c2 := dialPool(t, l)
	if v := versionOf(c2); v != "7.4.0" {
		t.Fatalf("client reached version %s after removal", v)
	}
	if n := fm1.count(); n != before {
		t.Fatalf("removed replica got %d new connections", n-before)
	}
}

func TestReplicaDialFailover(t *testing.T) {
	r1 := newRedisReply(t, "+R1\r\n")
	m := newRedisReply(t, "+M\r\n")
	dead1, dead2 := deadAddr(t), deadAddr(t)
	s := newSentinel(t, m.addr())
	listReplicas(s, okReplica(dead1), okReplica(dead2), okReplica(r1.addr()))
	replicaReset(t, s)
	logs := captureLog(t)
	setTestMaster(t, m.addr())
	refreshOK(t)
	wantKeys(t, dead1, dead2, r1.addr())
	l := startReplicaServe(t)
	if seen := tally(t, l, 30); seen["+R1\r\n"] != 30 {
		t.Fatalf("clients reached %v, want only R1", seen)
	}
	if !strings.Contains(logs.String(), "=> "+dead1+"] Can't establish connection") &&
		!strings.Contains(logs.String(), "=> "+dead2+"] Can't establish connection") {
		t.Fatalf("no failed dial to a dead replica in 30 clients:\n%s", logs)
	}

	listReplicas(s, okReplica(dead1), okReplica(dead2))
	refreshOK(t)
	wantKeys(t, dead1, dead2)
	n := strings.Count(logs.String(), "Can't establish connection")
	if seen := tally(t, l, 10); seen["+M\r\n"] != 10 {
		t.Fatalf("clients reached %v, want only the master", seen)
	}
	if got := strings.Count(logs.String(), "Can't establish connection") - n; got != 20 {
		t.Fatalf("%d failed dials for 10 clients and 2 dead replicas, want 20", got)
	}
}

func TestReplicaPooledDialFailover(t *testing.T) {
	setPoolTimes(t, poolRetry, time.Hour, poolIdle)
	gone := newFakeMaster(t, "7.2.4")
	live := newFakeMaster(t, "7.4.0")
	fm := newFakeMaster(t, "7.2.4")
	s := newSentinel(t, fm.addr())
	listReplicas(s, okReplica(gone.addr()), okReplica(live.addr()))
	replicaReset(t, s)
	replicaPooling(t)
	setTestMaster(t, fm.addr())
	mp := currentPool()
	waitFor(t, "master pooling on", mp.supported)
	waitIdle(t, mp, 2)
	refreshOK(t)
	pg, pl := target(t, gone.addr()).pool, target(t, live.addr()).pool
	waitFor(t, "replica pooling on", func() bool { return pg.supported() && pl.supported() })
	waitIdle(t, pg, 2)
	gone.close()
	waitFor(t, "dead spares seen", func() bool { return gone.isGone(2) && gone.isGone(3) })
	logs := captureLog(t)
	l := startReplicaServe(t)
	for i := 0; i < 20; i++ {
		c := dialPool(t, l)
		if v := versionOf(c); v != "7.4.0" {
			t.Fatalf("client %d reached version %s", i, v)
		}
		c.c.Close()
		waitConns(t, 0)
	}
	if !strings.Contains(logs.String(), "=> "+gone.addr()+"] Can't establish connection") {
		t.Fatalf("no client tried the gone replica and moved on:\n%s", logs)
	}
	if n := idleCount(pg); n != 0 {
		t.Fatalf("%d idle connections to the gone replica, want its dead spares dropped", n)
	}

	listReplicas(s, okReplica(gone.addr()))
	refreshOK(t)
	c := dialPool(t, l)
	id := c.id()
	if v := versionOf(c); v != "7.2.4" {
		t.Fatalf("client reached version %s", v)
	}
	c.c.Close()
	waitIdle(t, mp, 3)
	if n := fm.resetsFor(id); n != 1 {
		t.Fatalf("%d RESETs on the master backend, want 1 from the pooled session", n)
	}
}

func TestReplicaNoneHealthyUsesMaster(t *testing.T) {
	cases := []struct {
		name string
		list func(r string) []fakeReplica
	}{
		{"empty list", func(r string) []fakeReplica { return nil }},
		{"all unhealthy", func(r string) []fakeReplica {
			return []fakeReplica{replicaWith(r, ",s_down", "ok"), replicaWith(r, "", "err")}
		}},
	}
	for _, c := range cases {
		t.Run(c.name+"/plain", func(t *testing.T) {
			r1 := newRedisReply(t, "+R1\r\n")
			m1, m2 := newRedisReply(t, "+M1\r\n"), newRedisReply(t, "+M2\r\n")
			s := newSentinel(t, m1.addr())
			listReplicas(s, c.list(r1.addr())...)
			replicaReset(t, s)
			setTestMaster(t, m1.addr())
			refreshOK(t)
			wantKeys(t)
			l := startReplicaServe(t)
			if seen := tally(t, l, 5); seen["+M1\r\n"] != 5 {
				t.Fatalf("clients reached %v, want the master", seen)
			}
			held := dialProxy(t, l)
			if got, err := ping(held); got != "+M1\r\n" {
				t.Fatalf("ping %q, %v", got, err)
			}
			setTestMaster(t, m2.addr())
			if b, err := io.ReadAll(held); err != nil || len(b) != 0 {
				t.Fatalf("master fallback session after master change: %q, %v, want EOF", b, err)
			}
			if got := readOnce(t, l); got != "+M2\r\n" {
				t.Fatalf("after master change: %q", got)
			}
		})
		t.Run(c.name+"/pooled", func(t *testing.T) {
			r1 := newRedis(t)
			fm := newFakeMaster(t, "7.2.4")
			s := newSentinel(t, fm.addr())
			listReplicas(s, c.list(r1.addr())...)
			replicaReset(t, s)
			replicaPooling(t)
			setTestMaster(t, fm.addr())
			mp := currentPool()
			waitFor(t, "master pooling on", mp.supported)
			waitIdle(t, mp, 2)
			refreshOK(t)
			wantKeys(t)
			l := startReplicaServe(t)
			cl := dialPool(t, l)
			id := cl.id()
			cl.c.Close()
			waitIdle(t, mp, 3)
			if n := fm.resetsFor(id); n != 1 {
				t.Fatalf("%d RESETs, want 1 from the pooled master session", n)
			}
			c2 := dialPool(t, l)
			if id2 := c2.id(); id2 != id {
				t.Fatalf("backend %d, want reused %d", id2, id)
			}
		})
	}
}

func TestReplicaPoolsPerReplica(t *testing.T) {
	fm1, fm2 := newFakeMaster(t, "7.2.4"), newFakeMaster(t, "6.0.20")
	m := newRedisReply(t, "+M\r\n")
	s := newSentinel(t, m.addr())
	listReplicas(s, okReplica(fm1.addr()), okReplica(fm2.addr()))
	replicaReset(t, s)
	replicaPooling(t)
	logs := captureLog(t)
	setTestMaster(t, m.addr())
	refreshOK(t)
	waitLog(t, logs, "[POOL] Replica "+fm1.addr()+" runs redis_version 7.2.4, pooling on")
	waitLog(t, logs, "[POOL] Replica "+fm2.addr()+" runs redis_version 6.0.20, pooling off, RESET needs 6.2.0")
	p1, p2 := target(t, fm1.addr()).pool, target(t, fm2.addr()).pool
	waitIdle(t, p1, 2)
	time.Sleep(50 * time.Millisecond)
	if n, conns := idleCount(p1), fm1.count(); n != 2 || conns != 3 {
		t.Fatalf("%d idle, %d connections, want 2 idle after detection plus 2", n, conns)
	}
	if p2.supported() || idleCount(p2) != 0 || fm2.count() != 1 {
		t.Fatalf("old replica: pooling %v, %d idle, %d connections", p2.supported(), idleCount(p2), fm2.count())
	}
	for _, addr := range []string{fm1.addr(), fm2.addr()} {
		if strings.Contains(logs.String(), "Master "+addr) {
			t.Fatalf("replica pool logged as master:\n%s", logs)
		}
	}
	l := startReplicaServe(t)
	ids := map[string][]int{}
	for i := 0; i < 30; i++ {
		c := dialPool(t, l)
		v := versionOf(c)
		ids[v] = append(ids[v], c.id())
		c.c.Close()
		waitConns(t, 0)
	}
	pooled, plain := ids["7.2.4"], ids["6.0.20"]
	if len(pooled) < 2 || len(plain) < 2 || len(pooled)+len(plain) != 30 {
		t.Fatalf("clients per version %v", ids)
	}
	for _, id := range pooled {
		if id != pooled[0] {
			t.Fatalf("pooled replica gave backends %v, want one reused", pooled)
		}
	}
	if n := fm1.resetsFor(pooled[0]); n != len(pooled) {
		t.Fatalf("%d RESETs on the pooled replica, want %d", n, len(pooled))
	}
	seen := map[int]bool{}
	for _, id := range plain {
		if seen[id] || fm2.resetsFor(id) != 0 {
			t.Fatalf("old replica backends %v reused or RESET", plain)
		}
		seen[id] = true
	}
	if n := fm2.count(); n != 1+len(plain) {
		t.Fatalf("%d connections to the old replica, want detection plus one per client", n)
	}
}

func TestReplicaMaxConnsBothPorts(t *testing.T) {
	r1, m := newRedisReply(t, "+R1\r\n"), newRedisReply(t, "+M\r\n")
	s := newSentinel(t, m.addr())
	listReplicas(s, okReplica(r1.addr()))
	replicaReset(t, s)
	*maxConns = 2
	logs := captureLog(t)
	setTestMaster(t, m.addr())
	refreshOK(t)
	ml := startServe(t)
	rl := startReplicaServe(t)
	c1, c2 := dialProxy(t, ml), dialProxy(t, rl)
	if got, err := ping(c1); got != "+M\r\n" {
		t.Fatalf("master port ping %q, %v", got, err)
	}
	if got, err := ping(c2); got != "+R1\r\n" {
		t.Fatalf("replica port ping %q, %v", got, err)
	}
	for _, l := range []*net.TCPListener{rl, ml} {
		c := dialProxy(t, l)
		if b, err := io.ReadAll(c); err != nil || len(b) != 0 {
			t.Fatalf("over the limit: got %q, %v, want close", b, err)
		}
	}
	if !strings.Contains(logs.String(), "Connection limit 2 reached") {
		t.Fatalf("limit not logged:\n%s", logs)
	}
	c1.Close()
	waitConns(t, 1)
	if got := readOnce(t, rl); got != "+R1\r\n" {
		t.Fatalf("after release: replica port ping %q", got)
	}
	c2.Close()
	waitConns(t, 0)
	if got := readOnce(t, ml); got != "+M\r\n" {
		t.Fatalf("after release: master port ping %q", got)
	}
}

func TestReplicaMasterPortUnchanged(t *testing.T) {
	fm := newFakeMaster(t, "7.2.4")
	rep := newFakeMaster(t, "7.2.4")
	s := newSentinel(t, fm.addr())
	listReplicas(s, okReplica(rep.addr()))
	replicaReset(t, s)
	setTestMaster(t, fm.addr())
	refreshOK(t)
	if currentPool() != nil || target(t, rep.addr()).pool != nil {
		t.Fatal("pool created with pooling off")
	}
	ml := startServe(t)
	startReplicaServe(t)
	sent := "PING\r\n" + mb("SET", "k", "v") + "*1\r\n$04\r\nPING\r\n" + mb("GET", "k") + mb("CLIENT", "ID")
	for i := 1; i <= 3; i++ {
		c := dialPool(t, ml)
		c.write(sent)
		c.expect("+PONG\r\n+OK\r\n+PONG\r\n$1\r\nv\r\n" + fmt.Sprintf(":%d\r\n", i))
		c.c.CloseWrite()
		if b, err := io.ReadAll(c.r); err != nil || len(b) != 0 {
			t.Fatalf("after half close: %q, %v", b, err)
		}
		waitFor(t, "backend closed", func() bool { return fm.isGone(i) })
		if got := fm.received(i); got != sent {
			t.Fatalf("master received %q, want %q", got, sent)
		}
	}
	if n, r := fm.count(), rep.count(); n != 3 || r != 0 {
		t.Fatalf("%d master connections, %d replica connections, want 3 and 0", n, r)
	}
}

func TestReplicaPortPlainBytes(t *testing.T) {
	m := newRedisReply(t, "+M\r\n")
	rep := newFakeMaster(t, "7.2.4")
	s := newSentinel(t, m.addr())
	listReplicas(s, okReplica(rep.addr()))
	replicaReset(t, s)
	setTestMaster(t, m.addr())
	refreshOK(t)
	rl := startReplicaServe(t)
	sent := "PING\r\n" + mb("GET", "k") + mb("CLIENT", "ID")
	c := dialPool(t, rl)
	c.write(sent)
	c.expect("+PONG\r\n$-1\r\n:1\r\n")
	c.c.Close()
	waitFor(t, "backend closed", func() bool { return rep.isGone(1) })
	if got := rep.received(1); got != sent {
		t.Fatalf("replica received %q, want %q", got, sent)
	}
}

func TestReplicaInterval(t *testing.T) {
	old := checkms
	t.Cleanup(func() { checkms = old })
	checkms = 0
	if d := replicaInterval(); d != replicaPoll || d != time.Second {
		t.Fatalf("interval %v with checkms 0, want %v", d, time.Second)
	}
	checkms = 75
	if d := replicaInterval(); d != 75*time.Millisecond {
		t.Fatalf("interval %v with checkms 75, want 75ms", d)
	}
}

func TestReplicaParsing(t *testing.T) {
	r1 := newRedis(t)
	s1 := newSentinel(t, r1.addr())
	full := "*1\r\n*10\r\n" + bulk("ip") + bulk("::1") + bulk("port") + bulk("6380") + bulk("flags") +
		bulk("slave") + bulk("master-link-status") + bulk("ok") + bulk("runid") + bulk("abc")
	cases := []struct {
		name, raw string
		want      []listedReplica
		err       bool
	}{
		{"error", "-ERR no such master\r\n", nil, true},
		{"empty", "*0\r\n", nil, false},
		{"entry not an array", "*1\r\n+x\r\n", nil, false},
		{"odd fields", "*1\r\n*3\r\n" + bulk("ip") + bulk("1.2.3.4") + bulk("port"), nil, false},
		{"non-string field", "*1\r\n*6\r\n" + bulk("ip") + "*0\r\n" + bulk("port") + bulk("1") +
			bulk("master-link-status") + bulk("ok"), nil, false},
		{"port out of range", "*1\r\n*6\r\n" + bulk("ip") + bulk("1.2.3.4") + bulk("port") + bulk("70000") +
			bulk("master-link-status") + bulk("ok"), nil, false},
		{"port not a number", "*1\r\n*6\r\n" + bulk("ip") + bulk("1.2.3.4") + bulk("port") + bulk("x") +
			bulk("master-link-status") + bulk("ok"), nil, false},
		{"ipv6", full, []listedReplica{{addr: "[::1]:6380"}}, false},
		{"reason flags", "*1\r\n*8\r\n" + bulk("ip") + bulk("1.2.3.4") + bulk("port") + bulk("1") +
			bulk("flags") + bulk("slave,o_down") + bulk("master-link-status") + bulk("ok"),
			[]listedReplica{{addr: "1.2.3.4:1", reason: "flags slave,o_down"}}, false},
		{"reason link", "*1\r\n*6\r\n" + bulk("ip") + bulk("1.2.3.4") + bulk("port") + bulk("1") +
			bulk("master-link-status") + bulk("err"),
			[]listedReplica{{addr: "1.2.3.4:1", reason: `master-link-status "err"`}}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			reset(t, s1)
			s1.set(func(f *sstate) { f.replicasRaw = c.raw })
			s, err := dialSentinel(s1.addr())
			if err != nil {
				t.Fatal(err)
			}
			defer s.conn.Close()
			got, err := s.replicas()
			if (err != nil) != c.err {
				t.Fatalf("error %v, want error %v", err, c.err)
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Fatalf("got %#v, want %#v", got, c.want)
			}
		})
	}
}

func TestReplicaUnresolvable(t *testing.T) {
	r1 := newRedis(t)
	s := newSentinel(t, r1.addr())
	listReplicas(s, fakeReplica{ip: "does-not-exist.invalid", port: "6379", link: "ok"}, okReplica(r1.addr()))
	replicaReset(t, s)
	logs := captureLog(t)
	refreshOK(t)
	waitLog(t, logs, "[REPLICA] Unable to resolve replica does-not-exist.invalid:6379")
	wantKeys(t, r1.addr())
}

func replicaChild(t *testing.T, env ...string) (*child, string) {
	t.Helper()
	addr, release := reserveAddr(t)
	release()
	return startChild(t, append(env, "REPLICALISTEN="+addr)...), addr
}

func childPing(t *testing.T, c *child, addr, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	got := ""
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", addr, time.Second)
		if err == nil {
			conn.SetDeadline(time.Now().Add(time.Second))
			got, _ = ping(conn)
			conn.Close()
			if got == want {
				return
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("%s replied %q, want %q\n%s%s", addr, got, want, c.stdout.String(), c.stderr.String())
}

func TestProcessReplicas(t *testing.T) {
	r1, r2 := newRedisReply(t, "+R1\r\n"), newRedisReply(t, "+R2\r\n")
	m := newRedisReply(t, "+M\r\n")
	s := newSentinel(t, m.addr())
	listReplicas(s, okReplica(r1.addr()))
	c, raddr := replicaChild(t, "SENTINEL="+s.addr(), "CHECKMS=50")
	c.reply(t, "+M\r\n")
	childPing(t, c, raddr, "+R1\r\n")
	listReplicas(s, okReplica(r2.addr()))
	childPing(t, c, raddr, "+R2\r\n")
	listReplicas(s)
	childPing(t, c, raddr, "+M\r\n")
	c.stop(t)
	out := c.stdout.String() + c.stderr.String()
	for _, want := range []string{
		"Listening for replica reads on " + raddr,
		"[REPLICA] Replica " + r1.addr() + " added",
		"[REPLICA] Replica " + r1.addr() + " removed: no longer listed",
		"[REPLICA] Replica " + r2.addr() + " removed: no longer listed",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("output lacks %q:\n%s", want, out)
		}
	}
}

func TestProcessNoReplicaListen(t *testing.T) {
	r1, m := newRedisReply(t, "+R1\r\n"), newRedisReply(t, "+M\r\n")
	s := newSentinel(t, m.addr())
	listReplicas(s, okReplica(r1.addr()))
	c := startChild(t, "SENTINEL="+s.addr(), "CHECKMS=50")
	c.reply(t, "+M\r\n")
	waitFor(t, "10 sentinel polls", func() bool { return conns(s) >= 10 })
	c.stop(t)
	if got := asks(s); len(got) != 0 {
		t.Fatalf("sentinel asked for replicas %v without REPLICALISTEN", got)
	}
	out := c.stdout.String() + c.stderr.String()
	if strings.Contains(out, "replica") || strings.Contains(out, "REPLICA") {
		t.Fatalf("replica output without REPLICALISTEN:\n%s", out)
	}
}

func TestProcessReplicaBadListen(t *testing.T) {
	code, out := runChild(t, "REPLICALISTEN=nonsense")
	if code == 0 || !strings.Contains(out, "Failed to resolve replica address") {
		t.Fatalf("exit %d, output %q", code, out)
	}
}

func TestReplicaPickCoversAll(t *testing.T) {
	replicaReset(t)
	replicaMu.Lock()
	for i := 0; i < 3; i++ {
		key := "127.0.0.1:" + strconv.Itoa(7000+i)
		replicaSet[key] = &replicaTarget{key: key, stop: make(chan struct{})}
	}
	replicaMu.Unlock()
	for i := 0; i < 50; i++ {
		tried := map[string]bool{}
		var order []string
		for rt := pickReplica(tried); rt != nil; rt = pickReplica(tried) {
			if tried[rt.key] {
				t.Fatalf("picked %s twice", rt.key)
			}
			tried[rt.key] = true
			order = append(order, rt.key)
		}
		if len(order) != 3 {
			t.Fatalf("tried %v, want all 3", order)
		}
	}
}

type fakeDNS struct {
	mu    sync.Mutex
	names map[string][]net.IPAddr
}

func swapLookup(t *testing.T, fn func(ctx context.Context, host string) ([]net.IPAddr, error)) {
	old := lookupIP
	lookupIP = fn
	t.Cleanup(func() { lookupIP = old })
}

func newFakeDNS(t *testing.T) *fakeDNS {
	d := &fakeDNS{names: map[string][]net.IPAddr{}}
	swapLookup(t, func(ctx context.Context, host string) ([]net.IPAddr, error) {
		d.mu.Lock()
		defer d.mu.Unlock()
		if ips, ok := d.names[host]; ok {
			return ips, nil
		}
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	})
	return d
}

func (d *fakeDNS) set(host string, ips ...string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(ips) == 0 {
		delete(d.names, host)
		return
	}
	var list []net.IPAddr
	for _, ip := range ips {
		list = append(list, net.IPAddr{IP: net.ParseIP(ip)})
	}
	d.names[host] = list
}

func TestReplicaAddressChange(t *testing.T) {
	a := newFakeMaster(t, "7.2.4")
	_, port, _ := net.SplitHostPort(a.addr())
	lb, err := net.Listen("tcp", net.JoinHostPort("127.0.0.2", port))
	if err != nil {
		t.Skipf("cannot listen on 127.0.0.2:%s: %v", port, err)
	}
	b := startFakeMaster(t, lb, "7.4.0")
	dns := newFakeDNS(t)
	dns.set("replica.test", "127.0.0.1")
	m := newRedisReply(t, "+M\r\n")
	s := newSentinel(t, m.addr())
	listReplicas(s, fakeReplica{ip: "replica.test", port: port, link: "ok"})
	replicaReset(t, s)
	replicaPooling(t)
	logs := captureLog(t)
	setTestMaster(t, m.addr())
	refreshOK(t)
	key := "replica.test:" + port
	old := target(t, key)
	if got := old.addr.String(); got != a.addr() {
		t.Fatalf("replica resolved to %s, want %s", got, a.addr())
	}
	waitFor(t, "replica pooling on", old.pool.supported)
	l := startReplicaServe(t)
	held := dialPool(t, l)
	if v := versionOf(held); v != "7.2.4" {
		t.Fatalf("client reached version %s", v)
	}
	refreshOK(t)
	if target(t, key) != old || isClosed(old.stop) {
		t.Fatal("refresh with the same address replaced the replica")
	}

	dns.set("replica.test", "127.0.0.2")
	refreshOK(t)
	want := "[REPLICA] Replica " + key + " removed: address changed to " + b.addr()
	waitLog(t, logs, want)
	waitLog(t, logs, "[REPLICA] Replica "+key+" added")
	if strings.Index(logs.String(), want) > strings.LastIndex(logs.String(), "[REPLICA] Replica "+key+" added") {
		t.Fatalf("new target added before the old one was removed:\n%s", logs)
	}
	if !isClosed(old.stop) || !old.pool.isClosed() {
		t.Fatal("old target kept its stop channel or pool open")
	}
	if b, err := io.ReadAll(held.r); err != nil || len(b) != 0 {
		t.Fatalf("session to the old address: %q, %v, want EOF", b, err)
	}
	nt := target(t, key)
	if nt == old || nt.addr.String() != b.addr() {
		t.Fatalf("target %s after the change, want %s", nt.addr, b.addr())
	}
	waitFor(t, "new pool on", nt.pool.supported)
	c := dialPool(t, l)
	if v := versionOf(c); v != "7.4.0" {
		t.Fatalf("client reached version %s after the address change", v)
	}
}

func TestReplicaLookupFails(t *testing.T) {
	r1 := newFakeMaster(t, "7.2.4")
	_, port, _ := net.SplitHostPort(r1.addr())
	dns := newFakeDNS(t)
	dns.set("replica.test", "127.0.0.1")
	m := newRedisReply(t, "+M\r\n")
	s := newSentinel(t, m.addr())
	known := fakeReplica{ip: "replica.test", port: port, link: "ok"}
	listReplicas(s, known)
	replicaReset(t, s)
	logs := captureLog(t)
	setTestMaster(t, m.addr())
	refreshOK(t)
	key := "replica.test:" + port
	old := target(t, key)

	dns.set("replica.test")
	fresh := fakeReplica{ip: "new.test", port: port, link: "ok"}
	listReplicas(s, known, fresh)
	refreshOK(t)
	waitLog(t, logs, "[REPLICA] Unable to resolve replica "+key)
	waitLog(t, logs, "[REPLICA] Unable to resolve replica new.test:"+port)
	if target(t, key) != old || isClosed(old.stop) {
		t.Fatal("a failed lookup replaced or removed the replica")
	}
	wantKeys(t, key)
	if strings.Contains(logs.String(), "removed") {
		t.Fatalf("a failed lookup removed a replica:\n%s", logs)
	}

	dns.set("replica.test", "127.0.0.1")
	dns.set("new.test", "127.0.0.1")
	refreshOK(t)
	wantKeys(t, key, "new.test:"+port)
	if target(t, key) != old {
		t.Fatal("replica replaced after its lookup worked again")
	}
	waitLog(t, logs, "[REPLICA] Replica new.test:"+port+" added")
}

func TestReplicaLookupBounded(t *testing.T) {
	r1 := newFakeMaster(t, "7.2.4")
	_, port, _ := net.SplitHostPort(r1.addr())
	m := newRedisReply(t, "+M\r\n")
	s := newSentinel(t, m.addr())
	down := fakeReplica{ip: "down.test", port: port, link: "ok"}
	listReplicas(s, down)
	replicaReset(t, s)
	timeoutms = 600
	var arrived atomic.Int32
	var locked, unbounded, stillUsed atomic.Bool
	var downStop chan struct{}
	swapLookup(t, func(ctx context.Context, host string) ([]net.IPAddr, error) {
		got := make(chan struct{})
		go func() {
			replicaMu.Lock()
			replicaMu.Unlock()
			close(got)
		}()
		select {
		case <-got:
		case <-time.After(300 * time.Millisecond):
			locked.Store(true)
		}
		deadline, ok := ctx.Deadline()
		if left := time.Until(deadline); !ok || left <= 0 || left > timeoutDur() {
			unbounded.Store(true)
		}
		switch host {
		case "down.test":
			return []net.IPAddr{{IP: net.IPv4(127, 0, 0, 1)}}, nil
		case "hang.test":
			if !isClosed(downStop) {
				stillUsed.Store(true)
			}
			<-ctx.Done()
			return nil, ctx.Err()
		}
		arrived.Add(1)
		for arrived.Load() < 3 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Millisecond):
			}
		}
		return []net.IPAddr{{IP: net.IPv4(127, 0, 0, 1)}}, nil
	})
	refreshOK(t)
	downStop = target(t, "down.test:"+port).stop
	down.flags = ",s_down"
	listReplicas(s,
		fakeReplica{ip: "a.test", port: port, link: "ok"},
		fakeReplica{ip: "b.test", port: port, link: "ok"},
		fakeReplica{ip: "c.test", port: port, link: "ok"},
		fakeReplica{ip: "hang.test", port: port, link: "ok"},
		down,
	)
	logs := captureLog(t)
	start := time.Now()
	refreshOK(t)
	d := time.Since(start)
	if locked.Load() {
		t.Fatal("lookup ran while replicaMu was held")
	}
	if unbounded.Load() {
		t.Fatalf("lookup context not bounded by %v", timeoutDur())
	}
	if stillUsed.Load() {
		t.Fatal("unhealthy replica still in use while a lookup hung")
	}
	wantKeys(t, "a.test:"+port, "b.test:"+port, "c.test:"+port)
	waitLog(t, logs, "[REPLICA] Unable to resolve replica hang.test:"+port)
	waitLog(t, logs, "[REPLICA] Replica down.test:"+port+" removed: flags slave,s_down")
	if d < timeoutDur()*8/10 || d > 3*timeoutDur() {
		t.Fatalf("refresh took %v with one hung lookup, want about %v", d, timeoutDur())
	}
}

func TestReplicaResolve(t *testing.T) {
	reset(t)
	for _, key := range []string{"localhost:6379", "127.0.0.1:1", "[::1]:2", "[fe80::1%lo]:3"} {
		got, err := resolveReplica(key)
		want, werr := net.ResolveTCPAddr("tcp", key)
		if err != nil || werr != nil || got.String() != want.String() {
			t.Errorf("%s: got %v, %v, net.ResolveTCPAddr gives %v, %v", key, got, err, want, werr)
		}
	}
	dns := newFakeDNS(t)
	dns.set("dual.test", "::1", "127.0.0.9", "127.0.0.8")
	dns.set("v6.test", "::1", "::2")
	dns.mu.Lock()
	dns.names["empty.test"] = []net.IPAddr{}
	dns.mu.Unlock()
	cases := []struct {
		key, want, err string
	}{
		{"dual.test:7", "127.0.0.9:7", ""},
		{"v6.test:7", "[::1]:7", ""},
		{"empty.test:7", "", "no addresses for empty.test"},
		{"missing.test:7", "", "no such host"},
		{"a]b:7", "", "unexpected ']'"},
	}
	for _, c := range cases {
		got, err := resolveReplica(c.key)
		switch {
		case c.err == "" && (err != nil || got.String() != c.want):
			t.Errorf("%s: got %v, %v, want %s", c.key, got, err, c.want)
		case c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err)):
			t.Errorf("%s: got %v, %v, want error %q", c.key, got, err, c.err)
		}
	}
}

func TestReplicaBadAddressSkipped(t *testing.T) {
	r1 := newRedis(t)
	s := newSentinel(t, r1.addr())
	listReplicas(s, fakeReplica{ip: "a]b", port: "6379", link: "ok"}, okReplica(r1.addr()))
	replicaReset(t, s)
	logs := captureLog(t)
	refreshOK(t)
	waitLog(t, logs, "[REPLICA] Unable to resolve replica a]b:6379")
	wantKeys(t, r1.addr())
}

func TestReplicaRemovedAfterPick(t *testing.T) {
	cases := []struct {
		name   string
		pooled bool
	}{
		{"plain", false},
		{"pooled", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rep := newFakeMaster(t, "7.2.4")
			m := newRedisReply(t, "+M\r\n")
			replicaReset(t)
			setTestMaster(t, m.addr())
			rt := &replicaTarget{key: rep.addr(), addr: resolve(t, rep.addr()), stop: make(chan struct{})}
			if c.pooled {
				rt.pool = newPool(rt.addr, "Replica")
				waitFor(t, "replica pooling on", rt.pool.supported)
				waitIdle(t, rt.pool, 2)
			}
			close(rt.stop)
			replicaMu.Lock()
			replicaSet[rt.key] = rt
			replicaMu.Unlock()
			t.Cleanup(func() {
				replicaMu.Lock()
				delete(replicaSet, rt.key)
				replicaMu.Unlock()
				if rt.pool != nil {
					rt.pool.close()
					rt.pool.wait()
				}
			})
			l := startReplicaServe(t)
			if got := readOnce(t, l); got != "+M\r\n" {
				t.Fatalf("client reached %q, want the master", got)
			}
			waitConns(t, 0)
			ids := []int{1}
			if c.pooled {
				ids = []int{2, 3}
			}
			waitFor(t, "backend to the removed replica closed", func() bool {
				for _, id := range ids {
					if rep.isGone(id) {
						return true
					}
				}
				return false
			})
			for _, id := range ids {
				if got := rep.received(id); got != "" {
					t.Fatalf("removed replica received %q on connection %d", got, id)
				}
			}
		})
	}
}
