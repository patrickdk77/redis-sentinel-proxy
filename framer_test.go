package main

import (
	"fmt"
	"math/rand/v2"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

func mb(args ...string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "*%d\r\n", len(args))
	for _, a := range args {
		fmt.Fprintf(&b, "$%d\r\n%s\r\n", len(a), a)
	}
	return b.String()
}

type reqResult struct {
	cmds     int64
	ok       bool
	boundary bool
}

func feedReq(chunks ...string) reqResult {
	var f reqFramer
	r := reqResult{ok: true}
	for _, c := range chunks {
		n, ok := f.feed([]byte(c))
		r.cmds += n
		if !ok {
			r.ok = false
			break
		}
	}
	r.boundary = f.boundary()
	return r
}

func bytesOf(s string) []string {
	out := make([]string, len(s))
	for i := range s {
		out[i] = s[i : i+1]
	}
	return out
}

func TestReqFramerCounts(t *testing.T) {
	cases := []struct {
		in       string
		cmds     int64
		boundary bool
	}{
		{mb("PING"), 1, true},
		{mb("SET", "k", "hello") + mb("GET", "k"), 2, true},
		{"*0\r\n", 0, true},
		{"*-1\r\n", 0, true},
		{"*-5\r\n" + mb("PING"), 1, true},
		{mb(""), 1, true},
		{mb("SET", "k", "a\r\n*1\r\n$4\r\nPING\r\n"), 1, true},
		{mb("CLIENT", "ID"), 1, true},
		{mb("client", "replyx"), 1, true},
		{mb("CLIENT"), 1, true},
		{mb("SCRIPT", "LOAD", "return 1"), 1, true},
		{mb("GET", "SUBSCRIBE"), 1, true},
		{mb(strings.Repeat("S", 33)), 1, true},
		{mb("SUBSCRIBE" + strings.Repeat(" ", 30)), 1, true},
		{"*2\r\n$3\r\nGET\r\n$1\r\nk", 0, false},
		{"*2\r\n$3\r\nGET\r\n", 0, false},
		{"*1\r\n$4\r\nPING\r", 0, false},
		{"*", 0, false},
		{"", 0, true},
	}
	for _, c := range cases {
		want := reqResult{cmds: c.cmds, ok: true, boundary: c.boundary}
		if got := feedReq(c.in); got != want {
			t.Errorf("%q: got %+v, want %+v", c.in, got, want)
		}
	}
}

func TestReqFramerTaints(t *testing.T) {
	cases := []string{
		"PING\r\n",
		"\r\n",
		" *1\r\n$4\r\nPING\r\n",
		"*01\r\n$4\r\nPING\r\n",
		"*00\r\n",
		"*-0\r\n",
		"*-01\r\n",
		"*+1\r\n$4\r\nPING\r\n",
		"* 1\r\n$4\r\nPING\r\n",
		"*\r\n",
		"*-\r\n",
		"*1x\r\n",
		"*1\n$4\r\nPING\r\n",
		"*1\r\r",
		"*1\r\n:4\r\n",
		"*1\r\n$-1\r\n",
		"*1\r\n$\r\n",
		"*1\r\n$04\r\nPING\r\n",
		"*1\r\n$4\r\nPINGxx",
		"*1\r\n$4\r\nPING\n",
		"*1\r\n$4\r\nPING\rx",
		"*1\r\n$4\n",
		"*1\r\n$4\rx",
		"*1234567890123456789\r\n",
		"*1\r\n$1234567890123456789\r\n",
		mb("PING") + "PING\r\n",
	}
	for _, c := range cases {
		if got := feedReq(c); got.ok {
			t.Errorf("%q accepted: %+v", c, got)
		}
	}
}

func TestReqFramerTaintCommands(t *testing.T) {
	cases := [][]string{
		{"SUBSCRIBE", "ch"},
		{"subscribe", "ch"},
		{"PSubscribe", "p*"},
		{"SSUBSCRIBE", "ch"},
		{"UNSUBSCRIBE"},
		{"PUNSUBSCRIBE"},
		{"SUNSUBSCRIBE"},
		{"MONITOR"},
		{"sync"},
		{"PSYNC", "?", "-1"},
		{"REPLCONF", "ACK", "0"},
		{"CLIENT", "REPLY", "OFF"},
		{"client", "reply", "skip"},
		{"SCRIPT", "DEBUG", "YES"},
		{"Script", "debug"},
	}
	for _, c := range cases {
		in := mb("PING") + mb(c...) + mb("PING")
		got := feedReq(in)
		if got.ok || got.cmds != 2 {
			t.Errorf("%q: got %+v, want tainted after 2 commands", c, got)
		}
		for i := 0; i <= len(in); i++ {
			if got := feedReq(in[:i], in[i:]); got.ok {
				t.Errorf("%q split at %d not tainted", c, i)
			}
		}
	}
}

func TestReqFramerSplits(t *testing.T) {
	in := mb("SET", "key", "a\r\n$3\r\n*1") + "*0\r\n" + mb("CLIENT", "ID") + "*-1\r\n" +
		mb("PING") + mb("") + mb("GET", strings.Repeat("k", 40)) + mb("CLIENT", "SETNAME", "x")
	want := reqResult{cmds: 6, ok: true, boundary: true}
	if got := feedReq(in); got != want {
		t.Fatalf("whole: got %+v, want %+v", got, want)
	}
	for i := 0; i <= len(in); i++ {
		if got := feedReq(in[:i], in[i:]); got != want {
			t.Fatalf("split at %d: got %+v, want %+v", i, got, want)
		}
		for j := i; j <= len(in); j++ {
			if got := feedReq(in[:i], in[i:j], in[j:]); got != want {
				t.Fatalf("split at %d,%d: got %+v, want %+v", i, j, got, want)
			}
		}
	}
	if got := feedReq(bytesOf(in)...); got != want {
		t.Fatalf("byte at a time: got %+v, want %+v", got, want)
	}
}

func TestReqFramerBoundary(t *testing.T) {
	in := mb("SET", "k", "v")
	var f reqFramer
	for i := 0; i < len(in); i++ {
		if i > 0 && f.boundary() {
			t.Fatalf("at boundary after %d of %d bytes", i, len(in))
		}
		if _, ok := f.feed([]byte{in[i]}); !ok {
			t.Fatalf("tainted at byte %d", i)
		}
	}
	if !f.boundary() {
		t.Fatal("not at boundary after a whole command")
	}
}

type replyEvent struct {
	end  int
	kind string
}

func feedReply(chunks ...string) ([]replyEvent, bool) {
	var f replyFramer
	var evs []replyEvent
	pos := 0
	for _, c := range chunks {
		b := []byte(c)
		for len(b) > 0 {
			n, end := f.next(b)
			if f.bad {
				return evs, true
			}
			b = b[n:]
			pos += n
			if end {
				kind := "reply"
				switch {
				case f.push():
					kind = "push"
				case f.isReset():
					kind = "reset"
				}
				evs = append(evs, replyEvent{pos, kind})
			}
		}
	}
	return evs, false
}

func kinds(evs []replyEvent) []string {
	var out []string
	for _, e := range evs {
		out = append(out, e.kind)
	}
	return out
}

func nestedReply(depth int) string {
	return strings.Repeat("*1\r\n", depth) + ":1\r\n"
}

func TestReplyFramerTypes(t *testing.T) {
	cases := []struct {
		in   string
		want []string
	}{
		{"+OK\r\n", []string{"reply"}},
		{"-ERR bad\r\n", []string{"reply"}},
		{":-12\r\n", []string{"reply"}},
		{"$5\r\nhello\r\n", []string{"reply"}},
		{"$0\r\n\r\n", []string{"reply"}},
		{"$-1\r\n", []string{"reply"}},
		{"*-1\r\n", []string{"reply"}},
		{"*0\r\n", []string{"reply"}},
		{"*2\r\n$1\r\na\r\n:2\r\n", []string{"reply"}},
		{"*3\r\n$-1\r\n*-1\r\n:2\r\n", []string{"reply"}},
		{"$7\r\n\r\n+OK\r\n\r\n", []string{"reply"}},
		{"_\r\n", []string{"reply"}},
		{",1.5\r\n", []string{"reply"}},
		{",inf\r\n", []string{"reply"}},
		{"#t\r\n", []string{"reply"}},
		{"(3492890328409238509324850943850943825024385\r\n", []string{"reply"}},
		{"!21\r\nSYNTAX invalid syntax\r\n", []string{"reply"}},
		{"=15\r\ntxt:Some string\r\n", []string{"reply"}},
		{"~2\r\n+a\r\n+b\r\n", []string{"reply"}},
		{"~0\r\n", []string{"reply"}},
		{"%2\r\n+k\r\n:1\r\n+k2\r\n*2\r\n:2\r\n%1\r\n+x\r\n_\r\n", []string{"reply"}},
		{"%0\r\n", []string{"reply"}},
		{">3\r\n$7\r\nmessage\r\n$2\r\nch\r\n$1\r\nx\r\n", []string{"push"}},
		{">2\r\n$10\r\ninvalidate\r\n*1\r\n$1\r\nk\r\n+OK\r\n", []string{"push", "reply"}},
		{">0\r\n", []string{"push"}},
		{"+RESET\r\n", []string{"reset"}},
		{"+RESETX\r\n", []string{"reply"}},
		{"+RESE\r\n", []string{"reply"}},
		{"+reset\r\n", []string{"reply"}},
		{"-RESET\r\n", []string{"reply"}},
		{"$5\r\nRESET\r\n", []string{"reply"}},
		{"*1\r\n+RESET\r\n", []string{"reply"}},
		{"+OK\r\n+RESET\r\n+RESET\r\n", []string{"reply", "reset", "reset"}},
		{nestedReply(maxFrameDepth), []string{"reply"}},
	}
	for _, c := range cases {
		evs, bad := feedReply(c.in)
		if bad || !reflect.DeepEqual(kinds(evs), c.want) {
			t.Errorf("%q: got %v bad=%v, want %v", c.in, kinds(evs), bad, c.want)
		}
		if !bad && len(evs) > 0 && evs[len(evs)-1].end != len(c.in) {
			t.Errorf("%q: last frame ends at %d, want %d", c.in, evs[len(evs)-1].end, len(c.in))
		}
	}
}

func TestReplyFramerTaints(t *testing.T) {
	cases := []string{
		"|1\r\n+a\r\n+b\r\n+OK\r\n",
		"$?\r\n;3\r\nabc\r\n;0\r\n",
		"*?\r\n:1\r\n.\r\n",
		"~?\r\n",
		".\r\n",
		";3\r\nabc\r\n",
		"x\r\n",
		"\r\n",
		"OK\r\n",
		"$-2\r\n",
		"$-0\r\n",
		"$01\r\nx\r\n",
		"$\r\n",
		"$+1\r\nx\r\n",
		"$ 1\r\nx\r\n",
		"!-1\r\n",
		"=-1\r\n",
		"~-1\r\n",
		"%-1\r\n",
		">-1\r\n",
		"*-2\r\n",
		"*01\r\n:1\r\n",
		"*1x\r\n",
		"$1234567890123456789\r\n",
		"$3\r\nabcX\r\n",
		"$3\r\nabc\rX",
		"$3\n",
		"$3\rx",
		"+OK\n",
		"+O\rK\r\n",
		":1\r\r",
		"*1\r\n>1\r\n+a\r\n",
		"%1\r\n+k\r\n>0\r\n",
		nestedReply(maxFrameDepth + 1),
		"+OK\r\n|1\r\n",
	}
	for _, c := range cases {
		if _, bad := feedReply(c); !bad {
			t.Errorf("%q accepted", c)
		}
		if _, bad := feedReply(bytesOf(c)...); !bad {
			t.Errorf("%q accepted byte at a time", c)
		}
	}
}

func TestReplyFramerSplits(t *testing.T) {
	in := "+OK\r\n" + "-ERR x\r\n" + ":42\r\n" + "$12\r\nhello\r\nworld\r\n" + "$-1\r\n" + "*-1\r\n" +
		"*3\r\n$1\r\na\r\n*0\r\n*2\r\n:1\r\n$0\r\n\r\n" + "_\r\n" + ",3.14\r\n" + "#f\r\n" +
		"(12345678901234567890\r\n" + "!5\r\nERR x\r\n" + "=8\r\ntxt:abcd\r\n" +
		"~1\r\n+m\r\n" + ">2\r\n$4\r\nnote\r\n$1\r\nx\r\n" + "%1\r\n$1\r\nk\r\n~1\r\n:1\r\n" +
		"+RESET\r\n" + "$6\r\n+RESET\r\n"
	want, bad := feedReply(in)
	if bad || len(want) != 18 {
		t.Fatalf("whole: %v bad=%v", want, bad)
	}
	if want[14].kind != "push" || want[16].kind != "reset" || want[17].kind != "reply" {
		t.Fatalf("kinds %v", kinds(want))
	}
	for i := 0; i <= len(in); i++ {
		got, bad := feedReply(in[:i], in[i:])
		if bad || !reflect.DeepEqual(got, want) {
			t.Fatalf("split at %d: %v bad=%v, want %v", i, got, bad, want)
		}
	}
	got, bad := feedReply(bytesOf(in)...)
	if bad || !reflect.DeepEqual(got, want) {
		t.Fatalf("byte at a time: %v bad=%v, want %v", got, bad, want)
	}
}

func TestReplyFramerStopsAfterTaint(t *testing.T) {
	var f replyFramer
	if _, end := f.next([]byte("|1\r\n")); end || !f.bad {
		t.Fatal("attribute not tainted")
	}
	if n, end := f.next([]byte("+OK\r\n")); n != 0 || end {
		t.Fatalf("parsed after taint: %d %v", n, end)
	}
}

func TestResetSupported(t *testing.T) {
	cases := []struct {
		v       string
		want    bool
		wantErr bool
	}{
		{"6.2.0", true, false},
		{"6.2.14", true, false},
		{"6.10.0", true, false},
		{"7.2.4", true, false},
		{"255.255.255", true, false},
		{"6.2", true, false},
		{"7", true, false},
		{"6.1.99", false, false},
		{"6.0.20", false, false},
		{"5.0.14", false, false},
		{"6", false, false},
		{"", false, true},
		{"6.2.0-rc1", false, true},
		{"v7.0.0", false, true},
		{"7.0.0.1", false, true},
		{"+7.0.0", false, true},
		{"7..0", false, true},
	}
	for _, c := range cases {
		got, err := resetSupported(c.v)
		if got != c.want || (err != nil) != c.wantErr {
			t.Errorf("%q: got %v, %v", c.v, got, err)
		}
	}
}

func testSeed(t *testing.T) uint64 {
	t.Helper()
	seed := uint64(time.Now().UnixNano())
	if v := os.Getenv("RSP_SEED"); v != "" {
		n, err := strconv.ParseUint(v, 10, 64)
		if err != nil {
			t.Fatalf("RSP_SEED %q: %v", v, err)
		}
		seed = n
	}
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("seed %d, rerun with RSP_SEED=%d", seed, seed)
		}
	})
	return seed
}

func randBytes(r *rand.Rand, n int) string {
	const alphabet = "ab*$+-:\r\n>%~_,#(!=|0123456789 "
	b := make([]byte, n)
	for i := range b {
		if r.IntN(4) == 0 {
			b[i] = byte(r.IntN(256))
		} else {
			b[i] = alphabet[r.IntN(len(alphabet))]
		}
	}
	return string(b)
}

func randLine(r *rand.Rand) string {
	b := []byte(randBytes(r, r.IntN(12)))
	for i, c := range b {
		if c == '\r' || c == '\n' {
			b[i] = 'x'
		}
	}
	return string(b)
}

func randReply(r *rand.Rand, depth int, top bool) string {
	types := "+-:$_,#(!=*~%"
	if top {
		types += ">"
	}
	if depth >= 6 {
		types = "+-:$_,#(!="
	}
	t := types[r.IntN(len(types))]
	switch t {
	case '+':
		if top && r.IntN(5) == 0 {
			return "+RESET\r\n"
		}
		return "+" + randLine(r) + "\r\n"
	case '-':
		return "-" + randLine(r) + "\r\n"
	case ':':
		return ":" + strconv.FormatInt(r.Int64N(2000)-1000, 10) + "\r\n"
	case '_':
		return "_\r\n"
	case ',':
		return "," + strconv.FormatFloat(r.NormFloat64(), 'g', -1, 64) + "\r\n"
	case '#':
		return "#" + []string{"t", "f"}[r.IntN(2)] + "\r\n"
	case '(':
		return "(" + strconv.FormatUint(r.Uint64(), 10) + strconv.FormatUint(r.Uint64(), 10) + "\r\n"
	case '$', '!', '=':
		if t == '$' && r.IntN(6) == 0 {
			return "$-1\r\n"
		}
		data := randBytes(r, r.IntN(40))
		if r.IntN(10) == 0 {
			data = "RESET"
		}
		return string(t) + strconv.Itoa(len(data)) + "\r\n" + data + "\r\n"
	}
	if t == '*' && r.IntN(6) == 0 {
		return "*-1\r\n"
	}
	n := r.IntN(4)
	out := string(t) + strconv.Itoa(n) + "\r\n"
	if t == '%' {
		n *= 2
	}
	for i := 0; i < n; i++ {
		out += randReply(r, depth+1, false)
	}
	return out
}

func randStream(r *rand.Rand, frames int) (string, []replyEvent) {
	var b strings.Builder
	var want []replyEvent
	for i := 0; i < frames; i++ {
		f := randReply(r, 0, true)
		if r.IntN(20) == 0 {
			d := 1 + r.IntN(maxFrameDepth)
			f = strings.Repeat(string("*~>"[r.IntN(2)])+"1\r\n", d) + ":1\r\n"
			if r.IntN(2) == 0 {
				f = ">1\r\n" + strings.Repeat("*1\r\n", d-1) + ":1\r\n"
			}
		}
		b.WriteString(f)
		kind := "reply"
		switch {
		case f[0] == '>':
			kind = "push"
		case f == "+RESET\r\n":
			kind = "reset"
		}
		want = append(want, replyEvent{b.Len(), kind})
	}
	return b.String(), want
}

func randCuts(r *rand.Rand, s string) []string {
	var out []string
	for len(s) > 0 {
		n := 1 + r.IntN(len(s))
		if r.IntN(3) == 0 {
			n = 1 + r.IntN(min(len(s), 8))
		}
		out = append(out, s[:n])
		s = s[n:]
	}
	return out
}

func TestReplyFramerRandom(t *testing.T) {
	r := rand.New(rand.NewPCG(testSeed(t), 1))
	for iter := 0; iter < 2000; iter++ {
		in, want := randStream(r, 1+r.IntN(20))
		chunks := randCuts(r, in)
		got, bad := feedReply(chunks...)
		if bad || !reflect.DeepEqual(got, want) {
			t.Fatalf("iteration %d: %q in %d chunks: got %v bad=%v, want %v", iter, in, len(chunks), got, bad, want)
		}
	}
}

var randCmdNames = []string{"GET", "SET", "PING", "ECHO", "HSET", "LPUSH", "EVAL", "MULTI", "EXEC", "",
	"get", "Set", strings.Repeat("X", maxNameLen), strings.Repeat("Y", maxNameLen+1)}

func randRequest(r *rand.Rand) (string, int64) {
	switch r.IntN(12) {
	case 0:
		return "*0\r\n", 0
	case 1:
		return "*-1\r\n", 0
	}
	args := []string{randCmdNames[r.IntN(len(randCmdNames))]}
	switch r.IntN(4) {
	case 0:
		args = []string{"CLIENT", []string{"ID", "SETNAME", "INFO", "replyx", "REPL"}[r.IntN(5)]}
	case 1:
		args = []string{"script", []string{"LOAD", "FLUSH", "debugx"}[r.IntN(3)]}
	}
	for n := r.IntN(5); n > 0; n-- {
		args = append(args, randBytes(r, r.IntN(60)))
	}
	return mb(args...), 1
}

func TestReqFramerRandom(t *testing.T) {
	r := rand.New(rand.NewPCG(testSeed(t), 2))
	for iter := 0; iter < 2000; iter++ {
		var b strings.Builder
		ends := map[int]int64{0: 0}
		var total int64
		for n := 1 + r.IntN(20); n > 0; n-- {
			req, cmds := randRequest(r)
			b.WriteString(req)
			total += cmds
			ends[b.Len()] = total
		}
		in := b.String()
		var f reqFramer
		var got int64
		pos := 0
		for _, chunk := range randCuts(r, in) {
			n, ok := f.feed([]byte(chunk))
			got += n
			pos += len(chunk)
			if !ok {
				t.Fatalf("iteration %d: %q tainted at %d", iter, in, pos)
			}
			want, boundary := ends[pos]
			if f.boundary() != boundary {
				t.Fatalf("iteration %d: %q: boundary %v at %d, want %v", iter, in, f.boundary(), pos, boundary)
			}
			if boundary && got != want {
				t.Fatalf("iteration %d: %q: %d commands at %d, want %d", iter, in, got, pos, want)
			}
		}
		if got != total {
			t.Fatalf("iteration %d: %q: %d commands, want %d", iter, in, got, total)
		}
	}
}
