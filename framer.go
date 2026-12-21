package main

const (
	maxFrameDepth = 32
	maxNameLen    = 32
	maxDigits     = 18
)

var taintCommands = map[string]bool{
	"SUBSCRIBE":    true,
	"PSUBSCRIBE":   true,
	"SSUBSCRIBE":   true,
	"UNSUBSCRIBE":  true,
	"PUNSUBSCRIBE": true,
	"SUNSUBSCRIBE": true,
	"MONITOR":      true,
	"SYNC":         true,
	"PSYNC":        true,
	"REPLCONF":     true,
}

type respNum struct {
	n      int64
	digits int
	neg    bool
}

func (d *respNum) add(c byte, signed bool) bool {
	switch {
	case c == '-' && signed && d.digits == 0 && !d.neg:
		d.neg = true
	case c >= '0' && c <= '9' && d.digits < maxDigits && (d.digits == 0 || d.n != 0):
		d.n = d.n*10 + int64(c-'0')
		d.digits++
	default:
		return false
	}
	return true
}

func (d *respNum) end() bool {
	return d.digits > 0 && !(d.neg && d.n == 0)
}

const (
	reqStart uint8 = iota
	reqCount
	reqCountLF
	reqArg
	reqArgLen
	reqArgLenLF
	reqData
	reqDataCR
	reqDataLF
)

type reqFramer struct {
	state uint8
	num   respNum
	args  int64
	arg   int64
	left  int64
	name  [2][maxNameLen]byte
	nlen  [2]int
}

func (f *reqFramer) boundary() bool {
	return f.state == reqStart
}

func (f *reqFramer) feed(b []byte) (int64, bool) {
	var cmds int64
	for i := 0; i < len(b); {
		if f.state == reqData {
			k := len(b) - i
			if int64(k) > f.left {
				k = int(f.left)
			}
			f.keep(b[i : i+k])
			i += k
			f.left -= int64(k)
			if f.left == 0 {
				f.state = reqDataCR
			}
			continue
		}
		c := b[i]
		i++
		switch f.state {
		case reqStart:
			if c != '*' {
				return cmds, false
			}
			f.num = respNum{}
			f.state = reqCount
		case reqCount:
			if c == '\r' {
				if !f.num.end() {
					return cmds, false
				}
				f.state = reqCountLF
			} else if !f.num.add(c, true) {
				return cmds, false
			}
		case reqCountLF:
			if c != '\n' {
				return cmds, false
			}
			if f.num.neg || f.num.n == 0 {
				f.state = reqStart
				continue
			}
			f.args, f.arg, f.nlen = f.num.n, 0, [2]int{}
			f.state = reqArg
		case reqArg:
			if c != '$' {
				return cmds, false
			}
			f.num = respNum{}
			f.state = reqArgLen
		case reqArgLen:
			if c == '\r' {
				if !f.num.end() {
					return cmds, false
				}
				f.state = reqArgLenLF
			} else if !f.num.add(c, false) {
				return cmds, false
			}
		case reqArgLenLF:
			if c != '\n' {
				return cmds, false
			}
			f.left = f.num.n
			if f.arg < 2 && f.left > maxNameLen {
				f.nlen[f.arg] = -1
			}
			f.state = reqData
			if f.left == 0 {
				f.state = reqDataCR
			}
		case reqDataCR:
			if c != '\r' {
				return cmds, false
			}
			f.state = reqDataLF
		case reqDataLF:
			if c != '\n' {
				return cmds, false
			}
			f.arg++
			if f.arg < f.args {
				f.state = reqArg
				continue
			}
			cmds++
			f.state = reqStart
			if f.blocked() {
				return cmds, false
			}
		}
	}
	return cmds, true
}

func (f *reqFramer) keep(p []byte) {
	if f.arg >= 2 || f.nlen[f.arg] < 0 {
		return
	}
	for _, c := range p {
		if c >= 'a' && c <= 'z' {
			c -= 'a' - 'A'
		}
		f.name[f.arg][f.nlen[f.arg]] = c
		f.nlen[f.arg]++
	}
}

func (f *reqFramer) blocked() bool {
	if f.nlen[0] < 0 {
		return false
	}
	name := f.name[0][:f.nlen[0]]
	if taintCommands[string(name)] {
		return true
	}
	if f.args < 2 || f.nlen[1] < 0 {
		return false
	}
	sub := f.name[1][:f.nlen[1]]
	switch string(name) {
	case "CLIENT":
		return string(sub) == "REPLY" || string(sub) == "TRACKING"
	case "SCRIPT":
		return string(sub) == "DEBUG"
	}
	return false
}

const (
	repType uint8 = iota
	repLine
	repLineLF
	repLen
	repLenLF
	repData
	repDataCR
	repDataLF
)

type replyFramer struct {
	state uint8
	typ   byte
	num   respNum
	left  int64
	stack [maxFrameDepth]int64
	depth int
	top   byte
	match int
	bad   bool
}

func (f *replyFramer) push() bool {
	return f.top == '>'
}

func (f *replyFramer) isReset() bool {
	return f.top == '+' && f.match == len("RESET")
}

func (f *replyFramer) fail() (int, bool) {
	f.bad = true
	return 0, false
}

func (f *replyFramer) elemDone() bool {
	f.state = repType
	for f.depth > 0 {
		f.stack[f.depth-1]--
		if f.stack[f.depth-1] > 0 {
			return false
		}
		f.depth--
	}
	return true
}

func (f *replyFramer) next(b []byte) (int, bool) {
	if f.bad {
		return 0, false
	}
	for i := 0; i < len(b); {
		if f.state == repData {
			k := len(b) - i
			if int64(k) > f.left {
				k = int(f.left)
			}
			i += k
			f.left -= int64(k)
			if f.left == 0 {
				f.state = repDataCR
			}
			continue
		}
		c := b[i]
		i++
		switch f.state {
		case repType:
			if f.depth == 0 {
				f.top, f.match = c, 0
			}
			f.typ = c
			switch c {
			case '+', '-', ':', '_', ',', '#', '(':
				f.state = repLine
			case '>':
				if f.depth > 0 {
					return f.fail()
				}
				f.num = respNum{}
				f.state = repLen
			case '$', '!', '=', '*', '~', '%':
				f.num = respNum{}
				f.state = repLen
			default:
				return f.fail()
			}
		case repLine:
			switch {
			case c == '\r':
				f.state = repLineLF
			case c == '\n':
				return f.fail()
			case f.depth == 0 && f.top == '+' && f.match >= 0:
				if f.match < len("RESET") && c == "RESET"[f.match] {
					f.match++
				} else {
					f.match = -1
				}
			}
		case repLineLF:
			if c != '\n' {
				return f.fail()
			}
			if f.elemDone() {
				return i, true
			}
		case repLen:
			if c == '\r' {
				if !f.num.end() {
					return f.fail()
				}
				f.state = repLenLF
			} else if !f.num.add(c, f.typ == '$' || f.typ == '*') {
				return f.fail()
			}
		case repLenLF:
			if c != '\n' {
				return f.fail()
			}
			if f.num.neg {
				if f.num.n != 1 {
					return f.fail()
				}
				if f.elemDone() {
					return i, true
				}
				continue
			}
			switch f.typ {
			case '$', '!', '=':
				f.left = f.num.n
				f.state = repData
				if f.left == 0 {
					f.state = repDataCR
				}
			default:
				n := f.num.n
				if f.typ == '%' {
					n *= 2
				}
				if n == 0 {
					if f.elemDone() {
						return i, true
					}
					continue
				}
				if f.depth == maxFrameDepth {
					return f.fail()
				}
				f.stack[f.depth] = n
				f.depth++
				f.state = repType
			}
		case repDataCR:
			if c != '\r' {
				return f.fail()
			}
			f.state = repDataLF
		case repDataLF:
			if c != '\n' {
				return f.fail()
			}
			if f.elemDone() {
				return i, true
			}
		}
	}
	return len(b), false
}
