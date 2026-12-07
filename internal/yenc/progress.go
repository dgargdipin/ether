package yenc

import "bytes"

// ProgressStep is how many more decoded bytes ProgressLines waits for
// between two reports.
const ProgressStep = 32 << 10

// ProgressLines passes lr's lines through unchanged and decodes the yEnc
// data lines a second time into a buffer of its own, calling report with
// the parsed header and the bytes decoded so far each time at least
// ProgressStep more are ready. Those bytes are never rewritten and must not
// be modified. Nothing in them is checked: whoever decodes the same lines
// (DecodeLines) checks the trailer. Parts announcing more than maxSize bytes
// (0 means DefaultMaxSize), or whose data overruns the announced size, are
// not reported, nor is anything after =yend.
func ProgressLines(lr LineReader, maxSize int64, report func(Header, []byte)) LineReader {
	if maxSize <= 0 {
		maxSize = DefaultMaxSize
	}
	return &progressLines{lr: lr, max: maxSize, report: report}
}

type progressLines struct {
	lr     LineReader
	max    int64
	report func(Header, []byte)

	h        Header
	begun    bool // =ybegin seen
	data     bool // past =ypart (or the first data line)
	stopped  bool
	escaped  bool
	buf      []byte
	scratch  []byte
	reported int
}

func (p *progressLines) ReadLine() ([]byte, error) {
	line, err := p.lr.ReadLine()
	if err == nil && !p.stopped {
		p.observe(line)
	}
	return line, err
}

func (p *progressLines) observe(line []byte) {
	if !p.begun {
		if bytes.HasPrefix(line, []byte(keyBegin)) {
			h, err := ParseBegin(line)
			p.h, p.begun, p.stopped = h, true, err != nil
		}
		return
	}
	if !p.data {
		p.data = true
		if bytes.HasPrefix(line, []byte(keyPart)) {
			p.stopped = ParsePart(line, &p.h) != nil
			p.start()
			return
		}
		if p.start(); p.stopped {
			return
		}
	}
	if bytes.HasPrefix(line, []byte(keyEnd)) {
		p.stopped = true
		return
	}
	n := len(p.buf)
	if cap(p.buf)-n >= len(line) {
		var w int
		w, p.escaped = DecodeLine(p.buf[n:n+len(line)], line, p.escaped)
		p.buf = p.buf[:n+w]
	} else {
		// Near the announced end: decode aside, so the buffer is never
		// reallocated and published bytes never move.
		if cap(p.scratch) < len(line) {
			p.scratch = make([]byte, len(line))
		}
		var w int
		w, p.escaped = DecodeLine(p.scratch[:len(line)], line, p.escaped)
		if w > cap(p.buf)-n {
			p.stopped = true // overruns the announced size
			return
		}
		p.buf = append(p.buf, p.scratch[:w]...)
	}
	if len(p.buf)-p.reported >= ProgressStep {
		p.reported = len(p.buf)
		p.report(p.h, p.buf)
	}
}

func (p *progressLines) start() {
	size := p.h.PartSize()
	if p.stopped || size <= 0 || size > p.max {
		p.stopped = true
		return
	}
	p.buf = make([]byte, 0, size)
}
