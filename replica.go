package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
)

type replicaTarget struct {
	key  string
	addr *net.TCPAddr
	stop chan struct{}
	pool *connPool
}

type listedReplica struct {
	addr   string
	reason string
}

var (
	replicaMu  sync.Mutex
	replicaSet = map[string]*replicaTarget{}
	lookupIP   = net.DefaultResolver.LookupIPAddr
)

func (s *sentinel) replicas() ([]listedReplica, error) {
	reply, err := s.do("SENTINEL", "REPLICAS", *masterName)
	if err != nil {
		return nil, err
	}
	if _, ok := reply.(respError); ok {
		reply, err = s.do("SENTINEL", "SLAVES", *masterName)
		if err != nil {
			return nil, err
		}
	}
	list, ok := reply.([]interface{})
	if !ok {
		return nil, fmt.Errorf("[REPLICA] Unexpected response from Sentinel %s: %v", s.addr, reply)
	}
	var out []listedReplica
	for _, entry := range list {
		m := fieldMap(entry)
		if m["ip"] == "" || m["port"] == "" {
			continue
		}
		if _, err := strconv.ParseUint(m["port"], 10, 16); err != nil {
			continue
		}
		r := listedReplica{addr: net.JoinHostPort(m["ip"], m["port"])}
		for _, f := range strings.Split(m["flags"], ",") {
			if f == "s_down" || f == "o_down" || f == "disconnected" {
				r.reason = "flags " + m["flags"]
			}
		}
		if r.reason == "" && m["master-link-status"] != "ok" {
			r.reason = fmt.Sprintf("master-link-status %q", m["master-link-status"])
		}
		out = append(out, r)
	}
	return out, nil
}

func askReplicas(addr string) ([]listedReplica, error) {
	s, err := dialSentinel(addr)
	if err != nil {
		return nil, err
	}
	defer s.conn.Close()
	return s.replicas()
}

func refreshReplicas() error {
	for _, addr := range sentinelSeeds() {
		list, err := askReplicas(addr)
		if err == nil {
			setReplicas(list)
			return nil
		}
		log.Println(err)
	}
	return errors.New("No Sentinels returned a valid replica list.")
}

func resolveReplica(key string) (*net.TCPAddr, error) {
	host, port, err := net.SplitHostPort(key)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeoutDur())
	defer cancel()
	ips, err := lookupIP(ctx, host)
	if err != nil {
		return nil, err
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("no addresses for %s", host)
	}
	pick := ips[0]
	for _, ip := range ips {
		if ip.IP.To4() != nil {
			pick = ip
			break
		}
	}
	n, _ := strconv.Atoi(port)
	return &net.TCPAddr{IP: pick.IP, Port: n, Zone: pick.Zone}, nil
}

func resolveReplicas(keys []string) map[string]*net.TCPAddr {
	found := make([]*net.TCPAddr, len(keys))
	var wg sync.WaitGroup
	for i, key := range keys {
		wg.Go(func() {
			addr, err := resolveReplica(key)
			if err != nil {
				log.Printf("[REPLICA] Unable to resolve replica %s: %s", key, err)
			}
			found[i] = addr
		})
	}
	wg.Wait()
	addrs := map[string]*net.TCPAddr{}
	for i, key := range keys {
		if found[i] != nil {
			addrs[key] = found[i]
		}
	}
	return addrs
}

func setReplicas(list []listedReplica) {
	healthy := map[string]bool{}
	reasons := map[string]string{}
	var keys []string
	for _, r := range list {
		switch {
		case r.reason != "":
			reasons[r.addr] = r.reason
		case !healthy[r.addr]:
			healthy[r.addr] = true
			keys = append(keys, r.addr)
		}
	}
	replicaMu.Lock()
	for key, rt := range replicaSet {
		if healthy[key] {
			continue
		}
		reason := reasons[key]
		if reason == "" {
			reason = "no longer listed"
		}
		removeReplica(rt, reason)
	}
	replicaMu.Unlock()
	addrs := resolveReplicas(keys)
	replicaMu.Lock()
	defer replicaMu.Unlock()
	for _, key := range keys {
		addr, resolved := addrs[key]
		if !resolved {
			continue
		}
		if rt := replicaSet[key]; rt != nil {
			if rt.addr.String() == addr.String() {
				continue
			}
			removeReplica(rt, "address changed to "+addr.String())
		}
		rt := &replicaTarget{key: key, addr: addr, stop: make(chan struct{})}
		if *pooling {
			rt.pool = newPool(addr, "Replica")
		}
		replicaSet[key] = rt
		log.Printf("[REPLICA] Replica %s added\n", key)
	}
}

func removeReplica(rt *replicaTarget, reason string) {
	delete(replicaSet, rt.key)
	close(rt.stop)
	if rt.pool != nil {
		rt.pool.close()
	}
	log.Printf("[REPLICA] Replica %s removed: %s\n", rt.key, reason)
}

func pollReplicas() {
	if err := refreshReplicas(); err != nil {
		log.Printf("[REPLICA] Error polling for replicas: %s\n", err)
	}
}

func replicaInterval() time.Duration {
	if checkms == 0 {
		return replicaPoll
	}
	return checkms * time.Millisecond
}

func replicaLoop() {
	for {
		pollReplicas()
		time.Sleep(replicaInterval())
	}
}

func pickReplica(tried map[string]bool) *replicaTarget {
	replicaMu.Lock()
	defer replicaMu.Unlock()
	var left []*replicaTarget
	for key, rt := range replicaSet {
		if !tried[key] {
			left = append(left, rt)
		}
	}
	if len(left) == 0 {
		return nil
	}
	return left[rand.IntN(len(left))] //nolint:gosec
}

func serveReplicas(listener *net.TCPListener) {
	accept(listener, func(conn *net.TCPConn) {
		go func() {
			defer activeConns.Add(-1)
			proxyReplica(conn)
		}()
	})
}

func proxyReplica(client *net.TCPConn) {
	from := client.RemoteAddr().String()
	tried := map[string]bool{}
	for rt := pickReplica(tried); rt != nil; rt = pickReplica(tried) {
		tried[rt.key] = true
		to := rt.addr.String()
		pooled := rt.pool != nil && rt.pool.supported()
		var redis *net.TCPConn
		var err error
		if pooled {
			redis, err = rt.pool.get()
		} else {
			var conn net.Conn
			if conn, err = net.DialTimeout("tcp", to, timeoutDur()); err == nil {
				redis = conn.(*net.TCPConn)
			}
		}
		if err != nil {
			log.Printf("[PROXY %s => %s] Can't establish connection: %s\n", from, to, err)
			continue
		}
		select {
		case <-rt.stop:
			redis.Close()
			continue
		default:
		}
		if pooled {
			pooledSession(client, redis, rt.pool, rt.stop)
		} else {
			proxySession(client, redis, to, rt.stop)
		}
		return
	}
	addr, stop, p := masterState()
	proxyMaster(client, addr, stop, p)
}
