// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

// Package moduleset turns a configurator moduleset (the collector's export,
// share/opensvc/moduleset_<name>.json) into a tree of source files and back, byte for byte
// (doc/implementation/cluster/SERVICE_DESCRIPTION.md section 8).
package moduleset

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"
)

// Kind is the kind of a JSON value.
type Kind int

const (
	Null Kind = iota
	Bool
	Number
	String
	Array
	Object
)

// Value is a JSON value that keeps the order of an object's keys and the text of a number.
type Value struct {
	Kind   Kind
	Bool   bool
	Text   string // a number's literal, a string's content
	Items  []Value
	Fields []Field
}

// Field is one key of an object.
type Field struct {
	Key   string
	Value Value
}

// Str is a string value.
func Str(s string) Value { return Value{Kind: String, Text: s} }

// Get is the value of key in an object, and whether it is there.
func (v Value) Get(key string) (Value, bool) {
	for _, f := range v.Fields {
		if f.Key == key {
			return f.Value, true
		}
	}
	return Value{}, false
}

// Set replaces the value of key in an object, or appends it.
func (v *Value) Set(key string, val Value) {
	for i := range v.Fields {
		if v.Fields[i].Key == key {
			v.Fields[i].Value = val
			return
		}
	}
	v.Fields = append(v.Fields, Field{key, val})
}

// Parse reads one JSON value, the order of the keys kept.
func Parse(data []byte) (Value, error) {
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	v, err := parseValue(d)
	if err != nil {
		return Value{}, err
	}
	if _, err := d.Token(); err != io.EOF {
		return Value{}, fmt.Errorf("data after the JSON value")
	}
	return v, nil
}

func parseValue(d *json.Decoder) (Value, error) {
	tok, err := d.Token()
	if err != nil {
		return Value{}, err
	}
	switch t := tok.(type) {
	case nil:
		return Value{Kind: Null}, nil
	case bool:
		return Value{Kind: Bool, Bool: t}, nil
	case json.Number:
		return Value{Kind: Number, Text: string(t)}, nil
	case string:
		return Str(t), nil
	case json.Delim:
		switch t {
		case '[':
			v := Value{Kind: Array, Items: []Value{}}
			for d.More() {
				item, err := parseValue(d)
				if err != nil {
					return Value{}, err
				}
				v.Items = append(v.Items, item)
			}
			_, err := d.Token()
			return v, err
		case '{':
			v := Value{Kind: Object, Fields: []Field{}}
			for d.More() {
				k, err := d.Token()
				if err != nil {
					return Value{}, err
				}
				val, err := parseValue(d)
				if err != nil {
					return Value{}, err
				}
				v.Fields = append(v.Fields, Field{k.(string), val})
			}
			_, err := d.Token()
			return v, err
		}
	}
	return Value{}, fmt.Errorf("unexpected token %v", tok)
}

// Style is how a JSON text is written, the one of Python's json.dumps that wrote it: the indent
// (empty: on one line), the separators, and whether every character beyond ASCII is escaped.
type Style struct {
	Indent    string `json:"indent"`
	ItemSep   string `json:"itemSep"`
	KeySep    string `json:"keySep"`
	ASCII     bool   `json:"ascii"`
	FinalLine bool   `json:"finalNewline"`
}

// Styles are the ones the exports and their values are found in, tried in this order.
var Styles = []Style{
	{Indent: "\t", ItemSep: ", ", KeySep: ": ", ASCII: true, FinalLine: true},
	{Indent: "    ", ItemSep: ",", KeySep: ": ", ASCII: true, FinalLine: true},
	{Indent: "    ", ItemSep: ",", KeySep: ": ", ASCII: false, FinalLine: true},
	{ItemSep: ", ", KeySep: ": ", ASCII: true},
	{ItemSep: ",", KeySep: ":", ASCII: true},
	{ItemSep: ", ", KeySep: ": ", ASCII: false},
	{ItemSep: ",", KeySep: ":", ASCII: false},
}

// Encode writes v in style s.
func Encode(v Value, s Style) []byte {
	var b bytes.Buffer
	encode(&b, v, s, 0)
	if s.FinalLine {
		b.WriteByte('\n')
	}
	return b.Bytes()
}

// StyleOf is the first style that writes v back as data exactly, and whether one does.
func StyleOf(data []byte, v Value) (Style, bool) {
	for _, s := range Styles {
		if bytes.Equal(Encode(v, s), data) {
			return s, true
		}
	}
	return Style{}, false
}

func encode(b *bytes.Buffer, v Value, s Style, depth int) {
	switch v.Kind {
	case Null:
		b.WriteString("null")
	case Bool:
		if v.Bool {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	case Number:
		b.WriteString(v.Text)
	case String:
		quote(b, v.Text, s.ASCII)
	case Array:
		if len(v.Items) == 0 {
			b.WriteString("[]")
			return
		}
		b.WriteByte('[')
		for i, item := range v.Items {
			if i > 0 {
				sep(b, s)
			}
			newline(b, s, depth+1)
			encode(b, item, s, depth+1)
		}
		newline(b, s, depth)
		b.WriteByte(']')
	case Object:
		if len(v.Fields) == 0 {
			b.WriteString("{}")
			return
		}
		b.WriteByte('{')
		for i, f := range v.Fields {
			if i > 0 {
				sep(b, s)
			}
			newline(b, s, depth+1)
			quote(b, f.Key, s.ASCII)
			b.WriteString(s.KeySep)
			encode(b, f.Value, s, depth+1)
		}
		newline(b, s, depth)
		b.WriteByte('}')
	}
}

// sep is the item separator, written as it is before the new line of an indented text (Python
// writes ", " then the new line: the space stays at the end of the line).
func sep(b *bytes.Buffer, s Style) { b.WriteString(s.ItemSep) }

func newline(b *bytes.Buffer, s Style, depth int) {
	if s.Indent == "" {
		return
	}
	b.WriteByte('\n')
	b.WriteString(strings.Repeat(s.Indent, depth))
}

// quote writes str as Python's json.dumps does: \" \\ \n \r \t \b \f, any other control
// character as \u00xx; with ascii, every character out of space..~ as \uxxxx (a surrogate pair
// beyond the basic plane).
func quote(b *bytes.Buffer, str string, ascii bool) {
	b.WriteByte('"')
	for _, r := range str {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		default:
			switch {
			case r < 0x20:
				fmt.Fprintf(b, `\u%04x`, r)
			case ascii && r > 0x7e:
				if r > 0xffff {
					r -= 0x10000
					fmt.Fprintf(b, `\u%04x\u%04x`, 0xd800+(r>>10), 0xdc00+(r&0x3ff))
				} else {
					fmt.Fprintf(b, `\u%04x`, r)
				}
			case r == utf8.RuneError:
				b.WriteString(string(r))
			default:
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
}
