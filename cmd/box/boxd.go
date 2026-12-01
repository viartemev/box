package main

import (
	"bytes"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"box/internal/config"
)

// updateBoxd rewrites one of box's own files in box.d (agents, services, tools)
// through a typed view of it, T: a struct of top-level keys, whose maps are
// sections of named entries. change edits the view; only what it changed goes
// back into the file, as text in place. The README says these files may be
// edited by hand, and a decode-and-marshal round trip would drop whatever the
// view does not know: fields it lacks (an agent's providers and files),
// comments, blank lines, order. A typo in a key stays too: box does not guess
// what was meant, the config load reports it.
func updateBoxd[T any](file, header string, change func(*T) error) (*config.Config, error) {
	return updateConfigFile(file, func(old []byte) ([]byte, error) {
		var before, after T
		if err := yaml.Unmarshal(old, &before); err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}
		// A second decode, not a copy: the maps of a copy would be shared.
		_ = yaml.Unmarshal(old, &after)
		makeMaps(&after)
		if err := change(&after); err != nil {
			return nil, err
		}
		doc := newYAMLDoc(old, header)
		if err := doc.apply(before, after); err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}
		return doc.bytes(old), nil
	})
}

// makeMaps fills the nil maps of a struct, so change can add to a section the
// file does not have yet.
func makeMaps(p any) {
	v := reflect.ValueOf(p).Elem()
	for i := range v.NumField() {
		if f := v.Field(i); f.Kind() == reflect.Map && f.IsNil() {
			f.Set(reflect.MakeMap(f.Type()))
		}
	}
}

// yamlDoc is a YAML file edited as lines. The parsed nodes only say where an
// entry starts; it ends where the indentation returns to its key's level.
type yamlDoc struct {
	lines   []string // each with its "\n"
	changed bool
}

func newYAMLDoc(data []byte, header string) *yamlDoc {
	s := string(data)
	if strings.TrimSpace(s) == "" {
		s = header
	}
	if s != "" && !strings.HasSuffix(s, "\n") {
		s += "\n"
	}
	lines := strings.SplitAfter(s, "\n")
	return &yamlDoc{lines: lines[:len(lines)-1]}
}

func (d *yamlDoc) bytes(old []byte) []byte {
	if !d.changed {
		return old
	}
	return []byte(strings.Join(d.lines, ""))
}

// apply writes into the document what differs between two views of it: an
// entry of a section is set or deleted, a top-level value set or deleted when
// it became empty. Entries equal in both views are not touched.
func (d *yamlDoc) apply(before, after any) error {
	b, a := reflect.ValueOf(before), reflect.ValueOf(after)
	for i := range a.NumField() {
		name := yamlName(a.Type().Field(i))
		if name == "" {
			continue
		}
		bf, af := b.Field(i), a.Field(i)
		if af.Kind() != reflect.Map {
			var err error
			switch {
			case reflect.DeepEqual(bf.Interface(), af.Interface()):
			case af.IsZero():
				err = d.delete(name)
			default:
				err = d.set(af.Interface(), name)
			}
			if err != nil {
				return err
			}
			continue
		}
		var keys []string
		for _, m := range []reflect.Value{bf, af} {
			for _, k := range m.MapKeys() {
				if !slices.Contains(keys, k.String()) {
					keys = append(keys, k.String())
				}
			}
		}
		// New entries are appended in a stable order.
		slices.Sort(keys)
		for _, k := range keys {
			bv, av := bf.MapIndex(reflect.ValueOf(k)), af.MapIndex(reflect.ValueOf(k))
			var err error
			switch {
			case !av.IsValid():
				err = d.delete(name, k)
			case !bv.IsValid() || !reflect.DeepEqual(bv.Interface(), av.Interface()):
				err = d.set(av.Interface(), name, k)
			}
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// set writes value at path. A struct over an existing entry is written field
// by field: fields equal to the stored ones keep their lines, and keys the
// struct does not have stay as they are.
func (d *yamlDoc) set(value any, path ...string) error {
	var n yaml.Node
	if err := n.Encode(value); err != nil {
		return err
	}
	return d.setNode(&n, structFields(value), path)
}

func (d *yamlDoc) setNode(n *yaml.Node, fields []string, path []string) error {
	root, err := d.root()
	if err != nil {
		return err
	}
	if root == nil {
		d.splice(len(d.lines), len(d.lines), render(path, n, 0, 2))
		return nil
	}
	if !isBlockMap(root) {
		return d.rewrite(setInNode(root, path, n, fields))
	}
	m, indent, step := root, 0, childStep(root)
	for i, key := range path {
		k, v := lookup(m, key)
		if k == nil {
			at := d.spanEnd(m.Content[len(m.Content)-2].Line, indent)
			d.splice(at, at, render(path[i:], n, indent, step))
			return nil
		}
		start, end := k.Line-1, d.spanEnd(k.Line, indent)
		last := i == len(path)-1
		switch {
		case last && (fields == nil || n.Kind != yaml.MappingNode || v.Kind != yaml.MappingNode):
			if v.Kind == yaml.ScalarNode && n.Kind == yaml.ScalarNode && n.LineComment == "" {
				n.LineComment = v.LineComment
			}
			d.splice(start, end, render(path[i:], n, indent, step))
			return nil
		case !isBlockMap(v):
			// A flow or empty value has no lines to edit: the entry is written anew.
			d.splice(start, end, render([]string{key}, setInNode(v, path[i+1:], n, fields), indent, step))
			return nil
		case last:
			return d.merge(path, v, n, fields)
		}
		next := v.Content[0].Column - 1
		m, indent, step = v, next, next-indent
	}
	return nil
}

// merge sets the fields of an entry one by one; v is the entry as stored.
func (d *yamlDoc) merge(path []string, v, n *yaml.Node, fields []string) error {
	for _, f := range fields {
		_, nv := lookup(n, f)
		_, ov := lookup(v, f)
		sub := append(slices.Clone(path), f)
		var err error
		switch {
		case nv == nil && ov != nil:
			err = d.delete(sub...)
		case nv != nil && (ov == nil || !sameValue(ov, nv)):
			err = d.setNode(nv, nil, sub)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// delete removes the entry at path with the comment right above it. A
// top-level key keeps its comment: above the first key it is the file's header.
func (d *yamlDoc) delete(path ...string) error {
	root, err := d.root()
	if err != nil || root == nil {
		return err
	}
	if !isBlockMap(root) {
		if deleteInNode(root, path) {
			return d.rewrite(root)
		}
		return nil
	}
	m, indent, step := root, 0, childStep(root)
	first := 0 // the first line an entry of m may take
	for i, key := range path {
		k, v := lookup(m, key)
		if k == nil {
			return nil
		}
		start, end := k.Line-1, d.spanEnd(k.Line, indent)
		if i < len(path)-1 && !isBlockMap(v) {
			if deleteInNode(v, path[i+1:]) {
				d.splice(start, end, render([]string{key}, v, indent, step))
			}
			return nil
		}
		if i < len(path)-1 {
			next := v.Content[0].Column - 1
			m, indent, step, first = v, next, next-indent, k.Line
			continue
		}
		if i > 0 {
			for start > first && isCommentAt(d.lines[start-1], indent) {
				start--
			}
		}
		// Entries separated by a blank line stay separated by one.
		switch {
		case (start == first || isBlank(d.lines[start-1])) && end < len(d.lines) && isBlank(d.lines[end]):
			end++
		case end == len(d.lines) && start > first && isBlank(d.lines[start-1]):
			start--
		}
		d.splice(start, end, "")
	}
	return nil
}

// root parses the document: nil for a file without keys (empty or comments only).
func (d *yamlDoc) root() (*yaml.Node, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(strings.Join(d.lines, "")), &doc); err != nil {
		return nil, err
	}
	if len(doc.Content) == 0 {
		return nil, nil
	}
	if r := doc.Content[0]; r.Kind == yaml.MappingNode {
		return r, nil
	}
	return nil, errors.New("ожидаются ключи верхнего уровня (ключ: значение)")
}

// spanEnd is the line after the entry whose key is on line (1-based) at indent:
// deeper lines and a list written at the key's own level belong to it, and so
// do blank lines and comments between them (YAML allows a comment at any
// indentation). After its last line, only comments deeper than the key are
// its own.
func (d *yamlDoc) spanEnd(line, indent int) int {
	end := line
scan:
	for e := line; e < len(d.lines); e++ {
		t := strings.TrimSpace(d.lines[e])
		in := indentOf(d.lines[e])
		switch {
		case t == "" || strings.HasPrefix(t, "#"):
		case in > indent || in == indent && (t == "-" || strings.HasPrefix(t, "- ")):
			end = e + 1
		default:
			break scan
		}
	}
	for end < len(d.lines) && strings.HasPrefix(strings.TrimSpace(d.lines[end]), "#") && indentOf(d.lines[end]) > indent {
		end++
	}
	return end
}

func indentOf(l string) int { return len(l) - len(strings.TrimLeft(l, " ")) }

func (d *yamlDoc) splice(start, end int, text string) {
	var add []string
	if text != "" {
		add = strings.SplitAfter(text, "\n")
		add = add[:len(add)-1]
	}
	d.lines = slices.Concat(d.lines[:start], add, d.lines[end:])
	d.changed = true
}

// rewrite replaces the whole document: a top level in flow style has no lines
// to edit.
func (d *yamlDoc) rewrite(root *yaml.Node) error {
	out, err := yaml.Marshal(root)
	if err != nil {
		return err
	}
	d.splice(0, len(d.lines), string(out))
	return nil
}

// render writes path: n as block YAML at indent, nested by step.
func render(path []string, n *yaml.Node, indent, step int) string {
	v := n
	for i := len(path) - 1; i > 0; i-- {
		v = &yaml.Node{Kind: yaml.MappingNode, Content: []*yaml.Node{keyNode(path[i]), v}}
	}
	m := &yaml.Node{Kind: yaml.MappingNode, Content: []*yaml.Node{keyNode(path[0]), v}}
	var b bytes.Buffer
	enc := yaml.NewEncoder(&b)
	enc.SetIndent(min(max(step, 2), 9))
	if err := enc.Encode(m); err != nil {
		// Only values box built itself are encoded here.
		panic(err)
	}
	enc.Close()
	pad := strings.Repeat(" ", indent)
	var out strings.Builder
	for _, l := range strings.SplitAfter(b.String(), "\n") {
		if strings.TrimSpace(l) != "" {
			out.WriteString(pad)
		}
		out.WriteString(l)
	}
	return out.String()
}

// setInNode is set on a parsed value, for values without lines of their own.
func setInNode(v *yaml.Node, path []string, n *yaml.Node, fields []string) *yaml.Node {
	if len(path) == 0 {
		if fields == nil || v.Kind != yaml.MappingNode || n.Kind != yaml.MappingNode {
			return n
		}
		for _, f := range fields {
			if _, nv := lookup(n, f); nv == nil {
				deleteInNode(v, []string{f})
			} else {
				v = setInNode(v, []string{f}, nv, nil)
			}
		}
		return v
	}
	if v.Kind != yaml.MappingNode || len(v.Content) == 0 {
		v = &yaml.Node{Kind: yaml.MappingNode}
	}
	for i := 0; i+1 < len(v.Content); i += 2 {
		if v.Content[i].Value == path[0] {
			v.Content[i+1] = setInNode(v.Content[i+1], path[1:], n, fields)
			return v
		}
	}
	v.Content = append(v.Content, keyNode(path[0]), setInNode(&yaml.Node{}, path[1:], n, fields))
	return v
}

func deleteInNode(v *yaml.Node, path []string) bool {
	if v.Kind != yaml.MappingNode {
		return false
	}
	for i := 0; i+1 < len(v.Content); i += 2 {
		if v.Content[i].Value != path[0] {
			continue
		}
		if len(path) > 1 {
			return deleteInNode(v.Content[i+1], path[1:])
		}
		v.Content = slices.Delete(v.Content, i, i+2)
		return true
	}
	return false
}

func lookup(m *yaml.Node, key string) (k, v *yaml.Node) {
	if m.Kind != yaml.MappingNode {
		return nil, nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if c := m.Content[i]; c.Kind == yaml.ScalarNode && c.Value == key {
			return c, m.Content[i+1]
		}
	}
	return nil, nil
}

func isBlockMap(n *yaml.Node) bool {
	return n.Kind == yaml.MappingNode && n.Style&yaml.FlowStyle == 0 && len(n.Content) > 0
}

// childStep is the indentation step of the file, for entries box adds.
func childStep(root *yaml.Node) int {
	for i := 1; i < len(root.Content); i += 2 {
		if v := root.Content[i]; isBlockMap(v) {
			return v.Content[0].Column - 1
		}
	}
	return 2
}

func sameValue(a, b *yaml.Node) bool {
	var x, y any
	if a.Decode(&x) != nil || b.Decode(&y) != nil {
		return false
	}
	return reflect.DeepEqual(x, y)
}

func keyNode(s string) *yaml.Node { return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: s} }

func isBlank(l string) bool { return strings.TrimSpace(l) == "" }

func isCommentAt(l string, indent int) bool {
	return strings.HasPrefix(l, strings.Repeat(" ", indent)+"#")
}

// structFields are the YAML keys of a struct value, nil for anything else.
func structFields(value any) []string {
	t := reflect.TypeOf(value)
	if t.Kind() != reflect.Struct {
		return nil
	}
	var names []string
	for i := range t.NumField() {
		if n := yamlName(t.Field(i)); n != "" {
			names = append(names, n)
		}
	}
	return names
}

func yamlName(f reflect.StructField) string {
	if !f.IsExported() {
		return ""
	}
	name, _, _ := strings.Cut(f.Tag.Get("yaml"), ",")
	switch name {
	case "-":
		return ""
	case "":
		return strings.ToLower(f.Name)
	}
	return name
}
