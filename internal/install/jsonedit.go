package install

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// The JSON files boxer merges into are the user's, usually committed, and an install followed by
// an uninstall has to leave them byte for byte as they were. Decoding into a map and encoding it
// back sorted the keys, reset the indent, turned CRLF into LF, dropped duplicate keys and rounded
// integers past 2^53. So an edit is rendered against the file as written: a value the edit did
// not change is copied out of the original bytes, and only the objects and arrays it changed are
// laid out again, in the file's own indent and line ending, with their members in their original
// order and new ones after them.

const bom = "\xef\xbb\xbf"

// jsonFile is a parsed JSON file with what it takes to write it back the way it came.
type jsonFile struct {
	bom        bool
	nl, indent string
	head, tail []byte // whitespace around the top-level value
	root       *jnode
}

// jnode is one value as written: its bytes, and for an object or array, its children.
type jnode struct {
	raw     []byte
	kind    byte // '{', '[', or 0 for a scalar
	keys    [][]byte
	names   []string
	members []*jnode // object values, or array elements
}

// readJSONFile reads path for an edit. A missing or blank file is an empty object; one that is
// not a plain JSON object is refused with the reason and the command that fixes it. m holds the
// values with numbers kept as written.
func readJSONFile(path, again string) (*jsonFile, map[string]any, error) {
	f := &jsonFile{nl: "\n", indent: "  ", tail: []byte("\n")}
	b, err := readFile(path, again)
	if err != nil && !os.IsNotExist(err) {
		return nil, nil, err
	}
	if b2, ok := bytes.CutPrefix(b, []byte(bom)); ok {
		f.bom, b = true, b2
	}
	m := map[string]any{}
	if len(bytes.TrimSpace(b)) == 0 {
		return f, m, nil
	}
	// A RawMessage checks the syntax and nothing else: decoding into any refused 1e400, valid JSON
	// past float64's range, as not JSON at all. The numbers are kept as written below.
	if err := json.Unmarshal(b, new(json.RawMessage)); err != nil {
		return nil, nil, notJSON(path, b, err, again)
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	if err := dec.Decode(&m); err != nil || m == nil {
		// Whether it is an object, not whether it has keys: `{}` is one, and refusing it failed
		// `boxer install` on a settings file a tool had just created.
		return nil, nil, fmt.Errorf("%s holds JSON that is not an object; not touching it\nfix: mv %s %s.bak, then run `%s` again", path, path, path, again)
	}
	f.nl = lineEnding(b)
	f.indent = detectIndent(b)
	s := &scanner{b: b}
	s.ws()
	f.head = b[:s.i]
	f.root = s.value()
	f.tail = b[s.i:]
	return f, m, nil
}

// notJSON is the refusal for a file that does not parse. A comment or a trailing comma is JSONC,
// which many tools accept and boxer would lose; anything else is a plain syntax error, and calling
// that JSONC sent the reader looking for comments in a file that had none.
func notJSON(path string, b []byte, err error, again string) error {
	off := len(b)
	var se *json.SyntaxError
	if errors.As(err, &se) && int(se.Offset) <= len(b) {
		off = int(se.Offset)
	}
	before := bytes.TrimRight(b[:max(off-1, 0)], " \t\r\n")
	if off > 0 && (b[off-1] == '/' || (strings.IndexByte("}]", b[off-1]) >= 0 && bytes.HasSuffix(before, []byte(",")))) {
		return fmt.Errorf("%s is not plain JSON; boxer edits only strict JSON, so comments or trailing commas (JSONC) would be lost\nfix: remove the comments and trailing commas from %s, then run `%s` again", path, path, again)
	}
	line := bytes.Count(b[:off], []byte("\n")) + 1
	return fmt.Errorf("%s is not valid JSON (%v, on line %d); not touching it\nfix: correct line %d of %s, then run `%s` again", path, err, line, line, path, again)
}

// detectIndent is the indent of the first indented member line, one that starts with a key, or two
// spaces. The first indented line of any kind was a file's ` {` when it began with a space, and
// every line boxer laid out was then indented by one space.
func detectIndent(b []byte) string {
	for _, line := range bytes.Split(b, []byte("\n")) {
		rest := bytes.TrimLeft(line, " \t")
		if n := len(line) - len(rest); n > 0 && bytes.HasPrefix(rest, []byte(`"`)) {
			return string(line[:n])
		}
	}
	return "  "
}

// bytes renders m in place of the file's top-level value.
func (f *jsonFile) bytes(m map[string]any) []byte {
	var out []byte
	if f.bom {
		out = append(out, bom...)
	}
	out = append(out, f.head...)
	out = append(out, f.render(f.root, m, 0)...)
	return append(out, f.tail...)
}

func (f *jsonFile) render(t *jnode, v any, depth int) []byte {
	if t != nil && sameJSON(t.raw, v) {
		return t.raw
	}
	var parts [][]byte
	switch v := v.(type) {
	case map[string]any:
		if t == nil || t.kind != '{' {
			break
		}
		// A repeated key is legal JSON and the last one wins; the others stay as they were.
		last := map[string]int{}
		for i, n := range t.names {
			last[n] = i
		}
		for i, n := range t.names {
			val, ok := v[n]
			switch {
			case !ok:
			case last[n] != i:
				parts = append(parts, member(t.keys[i], t.members[i].raw))
			default:
				parts = append(parts, member(t.keys[i], f.render(t.members[i], val, depth+1)))
			}
		}
		var added []string
		for k := range v {
			if !slices.Contains(t.names, k) {
				added = append(added, k)
			}
		}
		slices.Sort(added)
		for _, k := range added {
			key, _ := json.Marshal(k)
			parts = append(parts, member(key, f.render(nil, v[k], depth+1)))
		}
		return f.container('{', '}', parts, depth)
	case []any:
		if t == nil || t.kind != '[' {
			break
		}
		used := make([]bool, len(t.members))
		for i, e := range v {
			// The element as it was, wherever it now sits; else the one at its index, so an
			// element that changed keeps the parts of it that did not.
			var tmpl *jnode
			for j, c := range t.members {
				if !used[j] && sameJSON(c.raw, e) {
					tmpl, used[j] = c, true
					break
				}
			}
			if tmpl == nil && i < len(t.members) {
				tmpl = t.members[i]
			}
			parts = append(parts, f.render(tmpl, e, depth+1))
		}
		return f.container('[', ']', parts, depth)
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent(strings.Repeat(f.indent, depth), f.indent)
	_ = enc.Encode(v)
	return bytes.ReplaceAll(bytes.TrimRight(buf.Bytes(), "\n"), []byte("\n"), []byte(f.nl))
}

func member(key, val []byte) []byte {
	return append(append(append([]byte{}, key...), ": "...), val...)
}

func (f *jsonFile) container(open, close byte, parts [][]byte, depth int) []byte {
	if len(parts) == 0 {
		return []byte{open, close}
	}
	in := f.nl + strings.Repeat(f.indent, depth+1)
	out := append([]byte{open}, in...)
	out = append(out, bytes.Join(parts, []byte(","+in))...)
	out = append(out, f.nl+strings.Repeat(f.indent, depth)...)
	return append(out, close)
}

// sameJSON reports whether raw and v are the same value, comparing the canonical encoding so a
// number decoded as json.Number matches the float64 the same number decodes to elsewhere.
func sameJSON(raw []byte, v any) bool {
	var w any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if dec.Decode(&w) != nil {
		return false
	}
	a, err1 := json.Marshal(w)
	b, err2 := json.Marshal(v)
	return err1 == nil && err2 == nil && bytes.Equal(a, b)
}

// scanner splits JSON that json.Valid has accepted into values, keeping each one's bytes.
type scanner struct {
	b []byte
	i int
}

func (s *scanner) ws() {
	for s.i < len(s.b) && strings.IndexByte(" \t\r\n", s.b[s.i]) >= 0 {
		s.i++
	}
}

func (s *scanner) value() *jnode {
	s.ws()
	start, n := s.i, &jnode{}
	switch c := s.b[s.i]; c {
	case '{', '[':
		n.kind = c
		s.i++
		for {
			s.ws()
			if s.b[s.i] == '}' || s.b[s.i] == ']' {
				s.i++
				break
			}
			if c == '{' {
				k := s.i
				s.str()
				var name string
				_ = json.Unmarshal(s.b[k:s.i], &name)
				n.keys, n.names = append(n.keys, s.b[k:s.i]), append(n.names, name)
				s.ws()
				s.i++ // the colon
			}
			n.members = append(n.members, s.value())
			s.ws()
			if s.b[s.i] == ',' {
				s.i++
			}
		}
	case '"':
		s.str()
	default:
		for s.i < len(s.b) && strings.IndexByte(" \t\r\n,]}", s.b[s.i]) < 0 {
			s.i++
		}
	}
	n.raw = s.b[start:s.i]
	return n
}

func (s *scanner) str() {
	for s.i++; s.b[s.i] != '"'; s.i++ {
		if s.b[s.i] == '\\' {
			s.i++
		}
	}
	s.i++
}

// realPath follows a symlinked settings file to the file it names, so an edit lands there rather
// than replacing the link.
func realPath(path string) string {
	if fi, err := os.Lstat(path); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		if p, err := filepath.EvalSymlinks(path); err == nil {
			return p
		}
	}
	return path
}
