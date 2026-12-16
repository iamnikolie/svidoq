package postgres

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// pgType is what svidoq knows about a result column's type: its name and
// category from pg_type, and for an array, its element's.
type pgType struct {
	name     string
	category byte
	elemName string
	elemCat  byte
}

// One rule per type, the same in every output format: each value below
// renders through String in table, CSV and TSV output and through
// MarshalJSON in JSON output.

// JSONText is a json or jsonb value: nested JSON in --json output, compact
// JSON text everywhere else.
type JSONText []byte

// MarshalJSON emits the value as JSON, not as a string holding JSON.
func (j JSONText) MarshalJSON() ([]byte, error) {
	if !json.Valid(j) {
		return json.Marshal(string(j))
	}

	return j, nil
}

func (j JSONText) String() string { return string(j) }

// Array is a PostgreSQL array: a JSON array in every format.
type Array []any

func (a Array) String() string {
	b, err := json.Marshal([]any(a))
	if err != nil {
		return fmt.Sprint([]any(a))
	}

	return string(b)
}

// Bytes is a bytea value, never dumped: its length, and the hex of its first
// bytes only when asked for.
type Bytes struct {
	N   int
	Hex string
}

func (b Bytes) String() string {
	if b.Hex == "" {
		return fmt.Sprintf("<bytea %d bytes>", b.N)
	}

	more := ""
	if len(b.Hex)/2 < b.N {
		more = "…"
	}

	return fmt.Sprintf("<bytea %d bytes: %s%s>", b.N, b.Hex, more)
}

// MarshalJSON emits {"bytes": N}, with "hex" when a prefix was asked for.
func (b Bytes) MarshalJSON() ([]byte, error) {
	if b.Hex == "" {
		return json.Marshal(map[string]int{"bytes": b.N})
	}

	return json.Marshal(struct {
		Bytes int    `json:"bytes"`
		Hex   string `json:"hex"`
	}{b.N, b.Hex})
}

// Cut is a long value of a type nobody reads whole — a vector, a tsvector —
// shown as its length and a short prefix.
type Cut struct {
	Type   string
	Length int
	Unit   string
	Prefix string
}

func (c Cut) String() string {
	return fmt.Sprintf("<%s %d %s: %s…>", c.Type, c.Length, c.Unit, c.Prefix)
}

// MarshalJSON emits the type, the length and the prefix.
func (c Cut) MarshalJSON() ([]byte, error) {
	return json.Marshal(map[string]any{"type": c.Type, c.Unit: c.Length, "prefix": c.Prefix})
}

// cutPrefix is how much of a vector or tsvector is shown.
const cutPrefix = 48

// convert turns one text-format value (binary for bytea) into its output
// form. raw is nil for NULL.
func convert(raw []byte, t pgType, byteaHex int) any {
	if raw == nil {
		return nil
	}

	if t.category == 'A' && t.elemName != "" {
		if v, ok := parseArray(string(raw), pgType{name: t.elemName, category: t.elemCat}, byteaHex); ok {
			return v
		}

		return string(raw)
	}

	if t.name == "bytea" {
		return bytesOf(raw, byteaHex)
	}

	return scalar(string(raw), t, byteaHex)
}

func bytesOf(b []byte, byteaHex int) Bytes {
	out := Bytes{N: len(b)}
	if byteaHex > 0 {
		out.Hex = hex.EncodeToString(b[:min(byteaHex, len(b))])
	}

	return out
}

// scalar converts one text value of a non-array type.
func scalar(s string, t pgType, byteaHex int) any {
	switch t.name {
	case "bool":
		return s == "t"
	case "int2", "int4", "int8", "oid":
		return json.Number(s)
	case "float4", "float8":
		if _, err := strconv.ParseFloat(s, 64); err == nil && !strings.ContainsAny(s, "aAiInN") {
			return json.Number(s)
		}

		return s // NaN, Infinity, -Infinity: not JSON numbers
	case "numeric":
		return s // exact, as text
	case "json", "jsonb":
		return JSONText(s)
	case "bytea":
		// Only array elements arrive here, in text form: \x followed by hex.
		if b, err := hex.DecodeString(strings.TrimPrefix(s, `\x`)); err == nil {
			return bytesOf(b, byteaHex)
		}

		return s
	case "timestamptz":
		return timestamptz(s)
	case "vector", "halfvec", "sparsevec":
		return cut(s, t.name, strings.Count(s, ",")+1, "dims")
	case "tsvector":
		return cut(s, t.name, utf8.RuneCountInString(s), "chars")
	}

	return s
}

func cut(s, typ string, length int, unit string) any {
	if utf8.RuneCountInString(s) <= cutPrefix {
		return s
	}

	runes := []rune(s)

	return Cut{Type: typ, Length: length, Unit: unit, Prefix: string(runes[:cutPrefix])}
}

// timestamptz reformats the server's ISO output (the session runs with
// TimeZone UTC and DateStyle ISO) as RFC 3339 in UTC. Infinity and BC dates,
// which RFC 3339 cannot spell, pass through as the server printed them.
func timestamptz(s string) any {
	for _, layout := range []string{"2006-01-02 15:04:05.999999999Z07", "2006-01-02 15:04:05.999999999Z07:00",
		"2006-01-02 15:04:05.999999999Z07:00:00"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC().Format(time.RFC3339Nano)
		}
	}

	return s
}

// parseArray reads a PostgreSQL array literal: {a,"b c",NULL,{1,2}}, with an
// optional [1:3]= dimension prefix. Elements are converted by elem's rule.
func parseArray(s string, elem pgType, byteaHex int) (Array, bool) {
	if strings.HasPrefix(s, "[") {
		eq := strings.Index(s, "=")
		if eq < 0 {
			return nil, false
		}

		s = s[eq+1:]
	}

	p := arrayParser{s: s, elem: elem, byteaHex: byteaHex}

	v, ok := p.array()
	if !ok || p.i != len(p.s) {
		return nil, false
	}

	return v, true
}

type arrayParser struct {
	s        string
	i        int
	elem     pgType
	byteaHex int
}

func (p *arrayParser) array() (Array, bool) {
	if p.i >= len(p.s) || p.s[p.i] != '{' {
		return nil, false
	}

	p.i++

	out := Array{}

	if p.i < len(p.s) && p.s[p.i] == '}' {
		p.i++

		return out, true
	}

	for {
		if p.i >= len(p.s) {
			return nil, false
		}

		switch p.s[p.i] {
		case '{':
			sub, ok := p.array()
			if !ok {
				return nil, false
			}

			out = append(out, sub)
		case '"':
			v, ok := p.quoted()
			if !ok {
				return nil, false
			}

			out = append(out, scalar(v, p.elem, p.byteaHex))
		default:
			start := p.i
			for p.i < len(p.s) && p.s[p.i] != ',' && p.s[p.i] != '}' {
				p.i++
			}

			v := strings.TrimSpace(p.s[start:p.i])
			if v == "NULL" {
				out = append(out, nil)
			} else {
				out = append(out, scalar(v, p.elem, p.byteaHex))
			}
		}

		if p.i >= len(p.s) {
			return nil, false
		}

		switch p.s[p.i] {
		case ',':
			p.i++
		case '}':
			p.i++

			return out, true
		default:
			return nil, false
		}
	}
}

func (p *arrayParser) quoted() (string, bool) {
	p.i++ // opening quote

	var b strings.Builder

	for p.i < len(p.s) {
		c := p.s[p.i]

		switch c {
		case '\\':
			if p.i+1 >= len(p.s) {
				return "", false
			}

			b.WriteByte(p.s[p.i+1])
			p.i += 2
		case '"':
			p.i++

			return b.String(), true
		default:
			b.WriteByte(c)
			p.i++
		}
	}

	return "", false
}
