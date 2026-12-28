package install

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
)

// Claude Code keeps user-scope MCP servers in one JSON file with much else. Only
// the bytes of our own member change.

const jsonServers = "mcpServers"

// member is one "key": value of a JSON object, as byte offsets.
type member struct {
	key                  string
	start, valueStart, n int // n is the offset after the value
}

// members lists the object that starts at data[at], and the offset after it.
func members(data []byte, at int) ([]member, int, error) {
	d := json.NewDecoder(bytes.NewReader(data[at:]))
	if t, err := d.Token(); err != nil || t != json.Delim('{') {
		return nil, 0, errors.New("not a JSON object")
	}
	var out []member
	for d.More() {
		start := at + int(d.InputOffset())
		start += bytes.IndexByte(data[start:], '"')
		key, err := d.Token()
		if err != nil {
			return nil, 0, err
		}
		var value json.RawMessage
		if err := d.Decode(&value); err != nil {
			return nil, 0, err
		}
		end := at + int(d.InputOffset())
		out = append(out, member{key: key.(string), start: start, valueStart: end - len(value), n: end})
	}
	if _, err := d.Token(); err != nil {
		return nil, 0, err
	}
	return out, at + int(d.InputOffset()), nil
}

// find returns the last member with a key, which is the one JSON readers use.
func find(list []member, key string) int {
	for i := len(list) - 1; i >= 0; i-- {
		if list[i].key == key {
			return i
		}
	}
	return -1
}

func decodeJSON(data []byte) (map[string]any, error) {
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	var doc map[string]any
	if err := d.Decode(&doc); err != nil {
		return nil, err
	}
	if _, err := d.Token(); err != io.EOF || doc == nil {
		return nil, errors.New("not one JSON object")
	}
	return doc, nil
}

// claudeFile is the parsed settings file.
type claudeFile struct {
	data    []byte
	doc     map[string]any
	servers map[string]any // nil without mcpServers
}

func parseClaude(data []byte) (*claudeFile, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		data = []byte("{}\n")
	}
	doc, err := decodeJSON(data)
	if err != nil {
		return nil, err
	}
	c := &claudeFile{data: data, doc: doc}
	if v, ok := doc[jsonServers]; ok {
		if c.servers, ok = v.(map[string]any); !ok {
			return nil, errors.New(jsonServers + " is not an object")
		}
	}
	return c, nil
}

func (c *claudeFile) entry(name string) (map[string]any, bool, error) {
	v, ok := c.servers[name]
	if !ok {
		return nil, false, nil
	}
	m, isMap := v.(map[string]any)
	if !isMap {
		return nil, false, fmt.Errorf("%s.%s is not an object", jsonServers, name)
	}
	return m, true, nil
}

func splice(data []byte, from, to int, with []byte) []byte {
	return slices.Concat(data[:from], with, data[to:])
}

// setMember sets key in the object at data[at].
func setMember(data []byte, at int, key string, value any, indent string) ([]byte, error) {
	list, end, err := members(data, at)
	if err != nil {
		return nil, err
	}
	text, err := json.MarshalIndent(value, indent, "  ")
	if err != nil {
		return nil, err
	}
	if i := find(list, key); i >= 0 {
		return splice(data, list[i].valueStart, list[i].n, text), nil
	}
	name, err := json.Marshal(key)
	if err != nil {
		return nil, err
	}
	pair := fmt.Appendf(nil, "\n%s%s: %s", indent, name, text)
	if len(list) == 0 {
		pair = append(pair, ("\n" + indent[2:])...)
		return splice(data, at+1, end-1, pair), nil
	}
	last := list[len(list)-1].n
	return splice(data, last, last, append([]byte{','}, pair...)), nil
}

// deleteMember removes key from the object at data[at].
func deleteMember(data []byte, at int, key string) ([]byte, error) {
	list, end, err := members(data, at)
	if err != nil {
		return nil, err
	}
	i := find(list, key)
	switch {
	case i < 0:
		return data, nil
	case i > 0:
		return splice(data, list[i-1].n, list[i].n, nil), nil
	case len(list) > 1:
		return splice(data, list[0].start, list[1].start, nil), nil
	}
	return splice(data, at+1, end-1, nil), nil
}

// with returns the file with the server entry set, or removed when entry is nil.
// dropEmpty also removes an mcpServers left empty.
func (c *claudeFile) with(name string, entry map[string]any, dropEmpty bool) ([]byte, error) {
	top := bytes.IndexByte(c.data, '{')
	out := c.data
	var err error
	want := map[string]any{}
	for k, v := range c.servers {
		want[k] = v
	}
	if entry != nil {
		want[name] = entry
	} else {
		delete(want, name)
	}
	switch {
	case c.servers == nil && entry == nil:
		return out, nil
	case c.servers == nil:
		out, err = setMember(out, top, jsonServers, want, "  ")
	case entry == nil && dropEmpty && len(want) == 0:
		out, err = deleteMember(out, top, jsonServers)
	default:
		var list []member
		if list, _, err = members(out, top); err != nil {
			return nil, err
		}
		at := list[find(list, jsonServers)].valueStart
		if entry != nil {
			out, err = setMember(out, at, name, entry, "    ")
		} else {
			out, err = deleteMember(out, at, name)
		}
	}
	if err != nil {
		return nil, err
	}
	// Check the result: nothing but our entry may differ.
	after, err := decodeJSON(out)
	if err != nil {
		return nil, fmt.Errorf("the edit would break the file: %w", err)
	}
	expected := map[string]any{}
	for k, v := range c.doc {
		expected[k] = v
	}
	if c.servers != nil || entry != nil {
		expected[jsonServers] = want
	}
	if entry == nil && dropEmpty && len(want) == 0 {
		delete(expected, jsonServers)
	}
	if !sameValue(after, expected) {
		return nil, errors.New("the edit would change more than our entry")
	}
	return out, nil
}

// sameValue compares decoded documents, whatever their Go types.
func sameValue(a, b any) bool {
	normal := func(v any) any {
		data, err := json.Marshal(v)
		if err != nil {
			return err
		}
		d := json.NewDecoder(bytes.NewReader(data))
		d.UseNumber()
		var out any
		if err := d.Decode(&out); err != nil {
			return err
		}
		return out
	}
	return reflect.DeepEqual(normal(a), normal(b))
}
