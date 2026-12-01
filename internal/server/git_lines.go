package server

import "bytes"

type gitLines struct {
	partial   []byte
	oversized bool
}

func (l *gitLines) feed(data []byte, emit func(string)) (int, error) {
	n := len(data)
	for len(data) > 0 {
		i := bytes.IndexAny(data, "\r\n")
		count := i
		if count < 0 {
			count = len(data)
		}
		if len(l.partial)+count > 256<<10 {
			l.oversized = true
		}
		if !l.oversized {
			l.partial = append(l.partial, data[:count]...)
		}
		if i < 0 {
			break
		}
		l.flush(emit)
		data = data[i+1:]
	}
	return n, nil
}
func (l *gitLines) flush(emit func(string)) {
	if !l.oversized {
		if line := string(bytes.Trim(l.partial, jsWhitespace)); line != "" {
			emit(line)
		}
	}
	l.partial = l.partial[:0]
	l.oversized = false
}

type gitLineWriter struct {
	gitLines
	emit func(string)
}

func (w *gitLineWriter) Write(data []byte) (int, error) { return w.feed(data, w.emit) }
