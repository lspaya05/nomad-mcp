package install

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
)

// Codex keeps its MCP servers as [mcp_servers.NAME] tables in config.toml. There
// is no editor that keeps comments and layout, so only the lines of our table
// change, and the result is parsed again to check that nothing else did.

const tomlServers = "mcp_servers"

type codexFile struct {
	data    []byte
	doc     map[string]any
	servers map[string]any
}

func decodeTOML(data []byte) (map[string]any, error) {
	doc := map[string]any{}
	_, err := toml.Decode(string(data), &doc)
	return doc, err
}

func parseCodex(data []byte) (*codexFile, error) {
	doc, err := decodeTOML(data)
	if err != nil {
		return nil, err
	}
	c := &codexFile{data: data, doc: doc}
	if v, ok := doc[tomlServers]; ok {
		if c.servers, ok = v.(map[string]any); !ok {
			return nil, errors.New(tomlServers + " is not a table")
		}
	}
	return c, nil
}

func (c *codexFile) entry(name string) (map[string]any, bool, error) {
	v, ok := c.servers[name]
	if !ok {
		return nil, false, nil
	}
	m, isMap := v.(map[string]any)
	if !isMap {
		return nil, false, fmt.Errorf("%s.%s is not a table", tomlServers, name)
	}
	return m, true, nil
}

var errHandWritten = errors.New("its [mcp_servers.NAME] table is written in a way that cannot be edited safely; change it by hand")

var byteOrderMark = []byte("\ufeff")

// without returns the file with every table of a server removed, and where the
// first one was. A server's settings may be spread over several, such as a
// per-tool subtable further down.
func (c *codexFile) without(name string) (out []byte, at int, err error) {
	q := regexp.QuoteMeta(name)
	header := regexp.MustCompile(`^\s*\[\s*mcp_servers\s*\.\s*(?:` + q + `|"` + q + `"|'` + q + `')\s*(?:\.[^\]]*)?\]\s*(?:#.*)?\r?\n?$`)
	// A mark before the first header would hide it.
	data, marked := bytes.CutPrefix(c.data, byteOrderMark)
	at = -1
	for {
		next, from, ok := c.cut(data, name, header)
		if !ok {
			break
		}
		data = next
		if at < 0 || from < at {
			at = from
		}
	}
	want := maps.Clone(c.servers)
	delete(want, name)
	if marked {
		data = slices.Concat(byteOrderMark, data)
		at += len(byteOrderMark)
	}
	if at < 0 || !c.unchangedBut(data, want) {
		return nil, 0, errHandWritten
	}
	return data, at, nil
}

// cut removes one table of the server from data. A line that looks like its
// header, or like the next table, may be inside a string or an array, so each
// pair is tried until everything but this server means what it did.
func (c *codexFile) cut(data []byte, name string, header *regexp.Regexp) (out []byte, at int, ok bool) {
	others := maps.Clone(c.servers)
	delete(others, name)
	lines := bytes.SplitAfter(data, []byte("\n"))
	for start := range lines {
		if !header.Match(lines[start]) {
			continue
		}
		for end := start + 1; end <= len(lines); end++ {
			if end < len(lines) {
				if t := bytes.TrimSpace(lines[end]); len(t) == 0 || t[0] != '[' {
					continue
				}
			}
			// Blank lines and comments before the next table belong to that one.
			last := end
			for last > start+1 {
				if t := bytes.TrimSpace(lines[last-1]); len(t) != 0 && t[0] != '#' {
					break
				}
				last--
			}
			head := bytes.Join(lines[:start], nil)
			tail := bytes.Join(lines[last:], nil)
			if len(tail) == 0 && (bytes.HasSuffix(head, []byte("\n\n")) || bytes.HasSuffix(head, []byte("\n\r\n"))) {
				head = bytes.TrimSuffix(bytes.TrimSuffix(head, []byte("\n")), []byte("\r"))
			}
			candidate := append(slices.Clip(head), tail...)
			if got, err := decodeTOML(candidate); err == nil {
				if m, isTable := got[tomlServers].(map[string]any); isTable {
					delete(m, name)
				}
				if c.sameButServers(got, others) {
					return candidate, len(head), true
				}
			}
		}
	}
	return nil, 0, false
}

// unchangedBut reports whether data means the original with other servers.
func (c *codexFile) unchangedBut(data []byte, servers map[string]any) bool {
	got, err := decodeTOML(data)
	return err == nil && c.sameButServers(got, servers)
}

// sameButServers reports whether got is the original with other servers.
func (c *codexFile) sameButServers(got map[string]any, servers map[string]any) bool {
	// An empty mcp_servers is the same as none.
	clean := func(doc map[string]any) map[string]any {
		doc = maps.Clone(doc)
		if m, ok := doc[tomlServers].(map[string]any); ok && len(m) == 0 {
			delete(doc, tomlServers)
		}
		return doc
	}
	expected := maps.Clone(c.doc)
	expected[tomlServers] = servers
	return reflect.DeepEqual(clean(got), clean(expected))
}

// with returns the file with the server entry set, or removed when entry is nil.
func (c *codexFile) with(name string, entry map[string]any) ([]byte, error) {
	base, at := c.data, -1
	if _, exists := c.servers[name]; exists {
		var err error
		if base, at, err = c.without(name); err != nil {
			return nil, err
		}
	}
	if entry == nil {
		return base, nil
	}
	var block strings.Builder
	if err := encodeTable(&block, []string{tomlServers, name}, entry); err != nil {
		return nil, err
	}
	var out []byte
	if at >= 0 && at < len(base) {
		out = splice(base, at, at, []byte(block.String()+"\n"))
	} else {
		out = slices.Clip(base)
		if len(out) > 0 && !bytes.Equal(out, byteOrderMark) {
			if out[len(out)-1] != '\n' {
				out = append(out, '\n')
			}
			out = append(out, '\n')
		}
		out = append(out, block.String()...)
	}
	servers := maps.Clone(c.servers)
	if servers == nil {
		servers = map[string]any{}
	}
	servers[name] = entry
	// Compare after a round trip, which settles the Go types.
	var probe strings.Builder
	if err := encodeTable(&probe, []string{tomlServers, name}, entry); err != nil {
		return nil, err
	}
	round, err := decodeTOML([]byte(probe.String()))
	if err != nil {
		return nil, err
	}
	servers[name] = round[tomlServers].(map[string]any)[name]
	if !c.unchangedBut(out, servers) {
		return nil, errHandWritten
	}
	return out, nil
}

// encodeTable writes one table and its subtables with full headers.
func encodeTable(b *strings.Builder, path []string, table map[string]any) error {
	fmt.Fprintf(b, "[%s]\n", strings.Join(path, "."))
	var subtables []string
	for _, k := range slices.Sorted(maps.Keys(table)) {
		if _, ok := table[k].(map[string]any); ok {
			subtables = append(subtables, k)
			continue
		}
		if err := toml.NewEncoder(b).Encode(map[string]any{k: table[k]}); err != nil {
			return err
		}
	}
	for _, k := range subtables {
		key, err := tomlKey(k)
		if err != nil {
			return err
		}
		b.WriteString("\n")
		if err := encodeTable(b, append(slices.Clip(path), key), table[k].(map[string]any)); err != nil {
			return err
		}
	}
	return nil
}

var bareKey = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

func tomlKey(k string) (string, error) {
	if !bareKey.MatchString(k) {
		return "", errHandWritten
	}
	return k, nil
}
