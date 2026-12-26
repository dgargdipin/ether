package store

import (
	"database/sql/driver"
	"encoding/json"
	"reflect"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

// PostgreSQL text, varchar and jsonb cannot hold U+0000 at all, and jsonb
// (and every json->> read) rejects a \u0000 escape. SQLite stores both. A
// server that writes either can never move to PostgreSQL, so neither engine
// gets them: every text value bound to a statement passes through
// storableText at the driver (CheckNamedValue on both connections), and the
// logical copy converts values already stored (logical.go).
//
// PostgreSQL also rejects invalid UTF-8. The PostgreSQL connection replaces
// it; the SQLite connection keeps it, because a Linux file name that is not
// UTF-8 is still a path the server must be able to open again.

// valueRepair records how a text value was cleaned. These are the only
// changes the store makes on its own: PostgreSQL cannot store the original
// at all. Every other value a copy cannot store unchanged is an error
// (move_values.go).
type valueRepair uint16

const (
	repairNUL     valueRepair = 1 << iota // dropped U+0000 characters
	repairJSONNUL                         // dropped \u0000 escapes from JSON text
	repairUTF8                            // replaced invalid UTF-8 with U+FFFD
)

var repairNames = []struct {
	bit  valueRepair
	name string
}{
	{repairNUL, "dropped NUL characters"},
	{repairJSONNUL, `dropped \u0000 escapes from JSON`},
	{repairUTF8, "replaced invalid UTF-8"},
}

func (r valueRepair) names() []string {
	var out []string
	for _, n := range repairNames {
		if r&n.bit != 0 {
			out = append(out, n.name)
		}
	}
	return out
}

const jsonNULEscape = `\u0000`

// storableText returns s without U+0000 and, when s is a JSON document,
// without \u0000 escapes. With validUTF8 it also replaces each run of
// invalid UTF-8 with U+FFFD. The common case (nothing to change) costs two
// substring scans and, with validUTF8, one validation pass.
func storableText(s string, validUTF8 bool) (string, valueRepair) {
	var r valueRepair
	if strings.IndexByte(s, 0) >= 0 {
		s = strings.ReplaceAll(s, "\x00", "")
		r |= repairNUL
	}
	if validUTF8 && !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "�")
		r |= repairUTF8
	}
	if strings.Contains(s, jsonNULEscape) {
		if t, ok := dropJSONNULEscapes(s); ok {
			s = t
			r |= repairJSONNUL
		}
	}
	return s, r
}

// dropJSONNULEscapes removes \u0000 escapes from the strings of a JSON
// object or array. Text that is not such a document is left alone: a
// release name may legitimately contain the six characters `\u0000`.
func dropJSONNULEscapes(s string) (string, bool) {
	trimmed := strings.TrimLeft(s, " \t\r\n")
	if trimmed == "" || (trimmed[0] != '{' && trimmed[0] != '[') || !json.Valid([]byte(s)) {
		return s, false
	}
	var b strings.Builder
	b.Grow(len(s))
	changed, inString := false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !inString {
			inString = c == '"'
			b.WriteByte(c)
			continue
		}
		switch c {
		case '"':
			inString = false
		case '\\':
			// Valid JSON: an escape is always complete.
			if s[i+1] == 'u' && s[i+2:i+6] == "0000" {
				i += 5
				changed = true
				continue
			}
			b.WriteByte(c)
			b.WriteByte(s[i+1])
			i++
			continue
		}
		b.WriteByte(c)
	}
	return b.String(), changed
}

// The write guard. A caller that hands the store NUL is a bug somewhere
// upstream (a provider, a plugin, a parser): log each kind of change once
// per process so it is found, and store the value both engines can hold.
var (
	guardRepairs [len(repairNamesIndex)]atomic.Bool
	guardTotal   atomic.Int64
)

var repairNamesIndex = [...]valueRepair{repairNUL, repairUTF8, repairJSONNUL}

func noteGuardRepair(r valueRepair) {
	if r == 0 {
		return
	}
	guardTotal.Add(1)
	for i, bit := range repairNamesIndex {
		if r&bit != 0 && guardRepairs[i].CompareAndSwap(false, true) {
			storeLog().Warn("store: a write carried text the database cannot keep; the value was cleaned before it was stored",
				"change", bit.names()[0])
		}
	}
}

// guardText cleans one bound argument of a type other than the plain
// driver values the callers handle first. ok reports that the returned
// value should replace the argument; otherwise the argument keeps its own
// conversion (a named string type, a driver.Valuer). With resolve, a
// Valuer's result replaces it whenever that result is a driver value, so
// database/sql does not call Value a second time.
func guardText(v any, validUTF8, resolve bool) (any, bool) {
	switch x := v.(type) {
	case *string:
		if x == nil {
			return v, false
		}
		return guardChanged(*x, validUTF8)
	case driver.Valuer:
		if rv := reflect.ValueOf(x); rv.Kind() == reflect.Pointer && rv.IsNil() {
			return v, false
		}
		out, err := x.Value()
		if err != nil {
			return v, false
		}
		if s, ok := out.(string); ok {
			if clean, changed := guardChanged(s, validUTF8); changed {
				return clean, true
			}
		}
		if resolve && driver.IsValue(out) {
			return out, true
		}
		return v, false
	}
	if rv := reflect.ValueOf(v); rv.Kind() == reflect.String {
		return guardChanged(rv.String(), validUTF8)
	}
	return v, false
}

func guardChanged(s string, validUTF8 bool) (any, bool) {
	clean, r := storableText(s, validUTF8)
	if r == 0 {
		return nil, false
	}
	noteGuardRepair(r)
	return clean, true
}

// guardString cleans a plain string argument in place. It allocates only
// when the text changes.
func guardString(nv *driver.NamedValue, s string, validUTF8 bool) {
	if clean, r := storableText(s, validUTF8); r != 0 {
		noteGuardRepair(r)
		nv.Value = clean
	}
}

// CheckNamedValue cleans text arguments for SQLite. Plain driver values
// pass as they are; other types get database/sql's default conversion.
func (c *stmtConn) CheckNamedValue(nv *driver.NamedValue) error {
	switch x := nv.Value.(type) {
	case string:
		guardString(nv, x, false)
		return nil
	case nil, int64, float64, bool, []byte, time.Time:
		return nil
	}
	if v, ok := guardText(nv.Value, false, true); ok {
		nv.Value = v
		return nil
	}
	return driver.ErrSkip
}

// guardPostgresArg cleans text arguments (and text arrays) for PostgreSQL.
func guardPostgresArg(nv *driver.NamedValue) {
	switch x := nv.Value.(type) {
	case string:
		guardString(nv, x, true)
		return
	case nil, int64, int, int32, float64, bool, []byte, time.Time:
		return
	case []string:
		var copied []string
		for i, s := range x {
			clean, r := storableText(s, true)
			if r == 0 {
				continue
			}
			noteGuardRepair(r)
			if copied == nil {
				copied = append([]string(nil), x...)
			}
			copied[i] = clean
		}
		if copied != nil {
			nv.Value = copied
		}
		return
	}
	if v, ok := guardText(nv.Value, true, false); ok {
		nv.Value = v
	}
}
