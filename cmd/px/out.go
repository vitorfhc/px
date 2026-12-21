package main

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"strconv"
	"unicode/utf8"
)

// budget is the most stdout a command prints unless the agent asked for more.
const budget = 10000

// output is the one writer every command prints data through. It cuts only at
// a line end, so what reaches a pipe stays valid, and notes the cut on stderr.
type output struct {
	w      *bufio.Writer
	budget int    // 0: no budget
	n      int    // characters written
	more   int    // characters dropped
	line   []byte // the partial line
	hint   string // the flag that gets the rest
	// The command has --max: with no hint, the rest is --max TOTAL. A command
	// with neither has no way to more, so its note names none.
	maxHint bool
}

var stdout = &output{w: bufio.NewWriter(os.Stdout), budget: budget}

func (o *output) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			o.line = append(o.line, p...)
			break
		}
		o.line = append(o.line, p[:i+1]...)
		o.emit()
		p = p[i+1:]
	}
	return n, nil
}

func (o *output) emit() {
	n := utf8.RuneCount(o.line)
	if o.more == 0 && (o.budget == 0 || o.n+n <= o.budget) {
		o.w.Write(o.line)
		o.n += n
	} else {
		o.more += n
	}
	o.line = o.line[:0]
}

func (o *output) printf(format string, a ...any) { fmt.Fprintf(o, format, a...) }

func (o *output) flush() { o.w.Flush() }

func (o *output) close() {
	if len(o.line) > 0 {
		o.emit()
	}
	o.w.Flush()
	if o.more > 0 {
		hint := o.hint
		if hint == "" && o.maxHint {
			hint = "--max " + strconv.Itoa(o.n+o.more)
		}
		if hint == "" {
			note("output cut at %s chars, %s more", comma(o.n), comma(o.more))
		} else {
			note("output cut at %s chars, %s more: rerun with %s", comma(o.n), comma(o.more), hint)
		}
		o.more = 0
	}
}

// cut shortens s to max characters and says what is left and how to get it.
func cut(s string, max int) string {
	total := utf8.RuneCountInString(s)
	if total <= max {
		return s
	}
	return s[:runeOffset(s, max)] + fmt.Sprintf("…+%s chars: --max %d", comma(total-max), total)
}

// cutLine shortens one list line to w characters, marking the cut with "…".
func cutLine(s string, w int) (string, bool) {
	if utf8.RuneCountInString(s) <= w {
		return s, false
	}
	return s[:runeOffset(s, w-1)] + "…", true
}

func runeOffset(s string, n int) int {
	i := 0
	for n > 0 && i < len(s) {
		_, size := utf8.DecodeRuneInString(s[i:])
		i += size
		n--
	}
	return i
}

func comma(n int) string {
	s := strconv.Itoa(n)
	if n < 0 {
		return "-" + comma(-n)
	}
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

// size formats a byte count the way ls shows it: 512, 12.4K, 3.1M.
func size(n int64) string {
	switch {
	case n < 1000:
		return strconv.FormatInt(n, 10)
	case n < 1000*1000:
		return strconv.FormatFloat(float64(n)/1000, 'f', 1, 64) + "K"
	case n < 1000*1000*1000:
		return strconv.FormatFloat(float64(n)/1e6, 'f', 1, 64) + "M"
	}
	return strconv.FormatFloat(float64(n)/1e9, 'f', 1, 64) + "G"
}
