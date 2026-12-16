package postgres

import (
	"encoding/json"
	"testing"
)

func TestShortTypeName(t *testing.T) {
	for in, want := range map[string]string{
		"timestamp with time zone":      "timestamptz",
		"timestamp(3) with time zone":   "timestamptz(3)",
		"timestamp without time zone[]": "timestamp[]",
		"character varying(64)":         "varchar(64)",
		"character varying(64)[]":       "varchar(64)[]",
		"character(2)":                  "character(2)",
		"double precision":              "float8",
		"time(6) with time zone":        "timetz(6)",
		"numeric(12,2)":                 "numeric(12,2)",
		"vector(1536)":                  "vector(1536)",
		"jsonb":                         "jsonb",
		"text[]":                        "text[]",
	} {
		if got := shortTypeName(in); got != want {
			t.Errorf("shortTypeName(%q) = %q, want %q", in, got, want)
		}
	}
}

func asJSON(t *testing.T, v any) string {
	t.Helper()

	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal %#v: %v", v, err)
	}

	return string(b)
}

func TestConvert(t *testing.T) {
	text := pgType{name: "text", category: 'S'}
	cases := []struct {
		raw       string
		typ       pgType
		json, txt string
	}{
		{"t", pgType{name: "bool"}, `true`, "true"},
		{"42", pgType{name: "int8"}, `42`, "42"},
		{"1.5", pgType{name: "float8"}, `1.5`, "1.5"},
		{"NaN", pgType{name: "float8"}, `"NaN"`, "NaN"},
		{"-Infinity", pgType{name: "float4"}, `"-Infinity"`, "-Infinity"},
		{"12345678901234567890.12", pgType{name: "numeric"}, `"12345678901234567890.12"`, "12345678901234567890.12"},
		{`{"a": [1, 2]}`, pgType{name: "jsonb"}, `{"a":[1,2]}`, `{"a": [1, 2]}`},
		{"2026-12-16 10:00:00.5+00", pgType{name: "timestamptz"}, `"2026-12-16T10:00:00.5Z"`, "2026-12-16T10:00:00.5Z"},
		{"2026-12-16 10:00:00+05:30", pgType{name: "timestamptz"}, `"2026-12-16T04:30:00Z"`, "2026-12-16T04:30:00Z"},
		{"infinity", pgType{name: "timestamptz"}, `"infinity"`, "infinity"},
		{"1 day 02:00:00", pgType{name: "interval"}, `"1 day 02:00:00"`, "1 day 02:00:00"},
		{"10.0.0.1/8", pgType{name: "inet"}, `"10.0.0.1/8"`, "10.0.0.1/8"},
		{`{a,"b c","with \"q\"",NULL,"NULL"}`, pgType{name: "_text", category: 'A', elemName: "text", elemCat: 'S'},
			`["a","b c","with \"q\"",null,"NULL"]`, `["a","b c","with \"q\"",null,"NULL"]`},
		{`{{1,2},{3,NULL}}`, pgType{name: "_int4", category: 'A', elemName: "int4", elemCat: 'N'},
			`[[1,2],[3,null]]`, `[[1,2],[3,null]]`},
		{`[0:1]={7,8}`, pgType{name: "_int4", category: 'A', elemName: "int4", elemCat: 'N'}, `[7,8]`, `[7,8]`},
		{`{}`, pgType{name: "_int4", category: 'A', elemName: "int4", elemCat: 'N'}, `[]`, `[]`},
		{`{"{\"a\": 1}"}`, pgType{name: "_jsonb", category: 'A', elemName: "jsonb", elemCat: 'U'}, `[{"a":1}]`, `[{"a":1}]`},
		{`{"\\x0102"}`, pgType{name: "_bytea", category: 'A', elemName: "bytea", elemCat: 'U'}, `[{"bytes":2}]`, `[{"bytes":2}]`},
		{"plain", text, `"plain"`, "plain"},
		{"", text, `""`, ""},
	}

	for _, c := range cases {
		v := convert([]byte(c.raw), c.typ, 0)
		if got := asJSON(t, v); got != c.json {
			t.Errorf("%s %q: json %s, want %s", c.typ.name, c.raw, got, c.json)
		}

		if got := cellText(v); got != c.txt {
			t.Errorf("%s %q: text %q, want %q", c.typ.name, c.raw, got, c.txt)
		}
	}

	if v := convert(nil, text, 0); v != nil {
		t.Errorf("NULL converted to %#v", v)
	}
}

func cellText(v any) string {
	switch x := v.(type) {
	case interface{ String() string }:
		return x.String()
	case string:
		return x
	case bool:
		if x {
			return "true"
		}

		return "false"
	}

	return "?"
}

func TestBytea(t *testing.T) {
	b := convert([]byte{1, 2, 3, 4, 5}, pgType{name: "bytea"}, 0)
	if s := cellText(b); s != "<bytea 5 bytes>" {
		t.Errorf("bytea text %q", s)
	}

	if j := asJSON(t, b); j != `{"bytes":5}` {
		t.Errorf("bytea json %s", j)
	}

	b = convert([]byte{1, 2, 3, 4, 5}, pgType{name: "bytea"}, 2)
	if s := cellText(b); s != "<bytea 5 bytes: 0102…>" {
		t.Errorf("bytea hex text %q", s)
	}

	if j := asJSON(t, b); j != `{"bytes":5,"hex":"0102"}` {
		t.Errorf("bytea hex json %s", j)
	}
}

func TestCutLongValues(t *testing.T) {
	long := "["
	for i := 0; i < 100; i++ {
		if i > 0 {
			long += ","
		}

		long += "0.123"
	}

	long += "]"

	v := convert([]byte(long), pgType{name: "vector"}, 0)

	c, ok := v.(Cut)
	if !ok || c.Length != 100 || len([]rune(c.Prefix)) != cutPrefix {
		t.Fatalf("vector cut = %#v", v)
	}

	if short := convert([]byte("[1,2,3]"), pgType{name: "vector"}, 0); short != "[1,2,3]" {
		t.Errorf("a short vector is cut: %#v", short)
	}
}
