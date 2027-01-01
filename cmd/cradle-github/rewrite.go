package main

import (
	"bytes"
	"io"
)

type urlPrefix struct{ from, to string }

type jsonState int

const (
	jsonOutside  jsonState = iota // between strings
	jsonString                    // in a string that is copied as it is
	jsonURLValue                  // at the start of a URL field's value, which may have a prefix to replace
)

// urlRewriter replaces prefixes of the URLs in a JSON stream. It only changes
// string values of the keys "url" and "*_url", and copies all other bytes as
// they are, so text that users wrote keeps its URLs. It never holds more than
// one read's worth of the stream.
type urlRewriter struct {
	src      io.ReadCloser
	prefixes []urlPrefix

	in  []byte
	out []byte // rewritten, and not read yet
	buf []byte // the start of out's array, to use again
	err error  // of src, returned once out is empty

	state    jsonState
	escaped  bool   // the last byte in a string was a backslash that escapes the next
	tail     []byte // the end of the last string, with its opening quote if it is short enough
	urlField bool   // the next value belongs to a URL field
	held     []byte // the start of a URL value that may still match a prefix
}

func newURLRewriter(src io.ReadCloser, prefixes ...urlPrefix) *urlRewriter {
	return &urlRewriter{src: src, prefixes: prefixes, in: make([]byte, 32<<10)}
}

func (r *urlRewriter) Close() error { return r.src.Close() }

func (r *urlRewriter) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for len(r.out) == 0 && r.err == nil {
		n, err := r.src.Read(r.in)
		r.out = r.buf[:0]
		for _, b := range r.in[:n] {
			r.next(b)
		}
		if err != nil {
			r.err = err
			r.out = append(r.out, r.held...)
			r.held = r.held[:0]
		}
		r.buf = r.out
	}
	if len(r.out) == 0 {
		return 0, r.err
	}
	n := copy(p, r.out)
	r.out = r.out[n:]
	return n, nil
}

func (r *urlRewriter) next(b byte) {
	switch r.state {
	case jsonURLValue:
		r.held = append(r.held, b)
		if r.match() {
			return
		}
		r.held = r.held[:len(r.held)-1]
		r.out = append(r.out, r.held...)
		r.held = r.held[:0]
		r.state = jsonString
		r.inString(b)
	case jsonString:
		r.inString(b)
	default:
		r.outside(b)
	}
	r.out = append(r.out, b)
}

func (r *urlRewriter) outside(b byte) {
	switch b {
	case ' ', '\t', '\r', '\n':
	case '"':
		r.state = jsonString
		if r.urlField {
			r.state = jsonURLValue
		}
		r.urlField = false
		r.tail = append(r.tail[:0], b)
	case ':':
		r.urlField = string(r.tail) == `"url` || bytes.HasSuffix(r.tail, []byte("_url"))
	default:
		r.urlField = false
	}
}

func (r *urlRewriter) inString(b byte) {
	switch {
	case r.escaped:
		r.escaped = false
		b = 0 // an escaped quote doesn't start a key
	case b == '\\':
		r.escaped = true
	case b == '"':
		r.state = jsonOutside
		return
	}
	if len(r.tail) == len("_url") {
		copy(r.tail, r.tail[1:])
		r.tail = r.tail[:len(r.tail)-1]
	}
	r.tail = append(r.tail, b)
}

// match reports whether held can still become, or is, a prefix that ends where
// a part of the URL does. If it is one, match writes its replacement.
func (r *urlRewriter) match() bool {
	n := len(r.held) - 1
	last := r.held[n]
	for _, p := range r.prefixes {
		switch {
		case n < len(p.from) && string(r.held) == p.from[:n+1]:
			return true
		case string(r.held[:n]) == p.from && (last == '/' || last == '"'):
			r.out = append(append(r.out, p.to...), last)
			r.held = r.held[:0]
			r.state = jsonString
			if last == '"' {
				r.state = jsonOutside
			}
			return true
		}
	}
	return false
}
