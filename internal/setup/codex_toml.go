package setup

import (
	"bytes"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/pelletier/go-toml/v2"
	"github.com/pelletier/go-toml/v2/unstable"
)

// Codex's config.toml is written by hand, so setup changes the bytes of
// modalbox's entry and no others. This is not a TOML editor: a form of the
// entry that is not handled here is an error, and the user makes the change.

// codexEntryPath is where the entry is in the document.
var codexEntryPath = []string{"mcp_servers", mcpServerName}

// tomlItem is a table header or a key with its value. Offsets are into the
// document.
type tomlItem struct {
	path    []string // from the root of the document
	header  bool
	array   bool // a [[header]]
	inline  bool // inside an inline table
	inEntry bool // under a header that is part of the entry
	start   int  // of the key, or of the header's bracket
	lastKey int  // start of the key's last part
	value   int  // where the value starts; unset for a header
	end     int  // past the value, or past a header's key
	comment bool // the value has a comment in it
}

func (it tomlItem) at(path ...string) bool { return slices.Equal(it.path, path) }

func (it tomlItem) within(path []string) bool {
	return len(it.path) >= len(path) && slices.Equal(it.path[:len(path)], path)
}

// tomlItems lists the items of a document that is known to be valid.
func tomlItems(data []byte) ([]tomlItem, error) {
	var items []tomlItem
	var table []string
	inEntry := false

	var add func(node *unstable.Node, table []string, inline bool) tomlItem
	add = func(node *unstable.Node, table []string, inline bool) tomlItem {
		it := tomlItem{path: slices.Clone(table), inline: inline, inEntry: inEntry, start: -1}
		for keys := node.Key(); keys.Next(); {
			key := keys.Node()
			it.path = append(it.path, string(key.Data))
			it.lastKey = int(key.Raw.Offset)
			it.end = it.lastKey + int(key.Raw.Length)
			if it.start < 0 {
				it.start = it.lastKey
			}
		}
		if node.Kind != unstable.KeyValue {
			it.header, it.array = true, node.Kind == unstable.ArrayTable
			it.start = bytes.LastIndexByte(data[:it.start], '[')
			if it.array {
				it.start--
			}
			items = append(items, it)
			return it
		}
		it.value = it.end + bytes.IndexByte(data[it.end:], '=') + 1
		for it.value < len(data) && (data[it.value] == ' ' || data[it.value] == '\t') {
			it.value++
		}
		it.end, it.comment = tomlValueEnd(data, it.value)
		items = append(items, it)
		if value := node.Value(); value.Kind == unstable.InlineTable {
			for children := value.Children(); children.Next(); {
				add(children.Node(), it.path, true)
			}
		}
		return it
	}

	var p unstable.Parser
	p.Reset(data)
	for p.NextExpression() {
		node := p.Expression()
		if node.Kind == unstable.KeyValue {
			add(node, table, false)
			continue
		}
		header := add(node, nil, false)
		table, inEntry = header.path, header.within(codexEntryPath)
		items[len(items)-1].inEntry = inEntry
	}
	return items, p.Error()
}

// tomlValueEnd returns the offset past the value at i, and whether there is a
// comment in it.
func tomlValueEnd(data []byte, i int) (end int, comment bool) {
	for depth := 0; i < len(data); {
		switch data[i] {
		case '"', '\'':
			i = tomlStringEnd(data, i)
			continue
		case '[', '{':
			depth++
		case ']', '}':
			if depth == 0 {
				return i, comment
			}
			if depth--; depth == 0 {
				return i + 1, comment
			}
		case '#':
			if depth == 0 {
				return i, comment
			}
			comment = true
			i = lineEnd(data, i)
			continue
		case ',', ' ', '\t', '\r', '\n':
			if depth == 0 {
				return i, comment
			}
		}
		i++
	}
	return len(data), comment
}

// tomlStringEnd returns the offset past the string that starts at i.
func tomlStringEnd(data []byte, i int) int {
	quote := data[i]
	triple := bytes.Repeat(data[i:i+1], 3)
	multiline := bytes.HasPrefix(data[i:], triple)
	if multiline {
		i += 2
	}
	for i++; i < len(data); i++ {
		switch {
		case data[i] == '\\' && quote == '"':
			i++
		case data[i] == quote && !multiline:
			return i + 1
		case bytes.HasPrefix(data[i:], triple):
			// The string itself may end in one or two quotes.
			for i < len(data) && data[i] == quote {
				i++
			}
			return i
		}
	}
	return len(data)
}

func lineStart(data []byte, i int) int { return bytes.LastIndexByte(data[:i], '\n') + 1 }

// lineEnd returns the offset past the line that i is in, with its line ending.
func lineEnd(data []byte, i int) int {
	if n := bytes.IndexByte(data[i:], '\n'); n >= 0 {
		return i + n + 1
	}
	return len(data)
}

// insertLines puts whole lines at i, which is the start of a line or the end of
// the document, with the document's line endings.
func insertLines(data []byte, i int, lines ...string) []byte {
	eol := "\n"
	if n := bytes.IndexByte(data, '\n'); n > 0 && data[n-1] == '\r' {
		eol = "\r\n"
	}
	text := strings.Join(lines, eol) + eol
	if i > 0 && data[i-1] != '\n' {
		text = eol + strings.TrimSuffix(text, eol) // still no final line ending
	}
	return slices.Insert(slices.Clone(data), i, []byte(text)...)
}

// setCodexEntry sets command and args in the modalbox entry of data, adding the
// entry if there is none. doc is data parsed; it is changed in the same way.
func setCodexEntry(data []byte, doc, servers, entry map[string]any, command string, args []string) ([]byte, error) {
	items, err := tomlItems(data)
	if err != nil {
		return nil, err
	}
	_, exists := servers[mcpServerName]

	list := make([]any, len(args))
	for i, a := range args {
		list[i] = a
	}
	out := data
	var missing []string // as `key = value`
	for _, set := range []struct {
		key   string
		value any
	}{{"args", list}, {"command", command}} {
		old, has := entry[set.key]
		if has && reflect.DeepEqual(old, set.value) {
			continue
		}
		line, err := toml.Marshal(map[string]any{set.key: set.value})
		if err != nil {
			return nil, err
		}
		text := strings.TrimSpace(string(line))
		entry[set.key] = set.value
		if !has {
			missing = slices.Insert(missing, 0, text)
			continue
		}
		i := slices.IndexFunc(items, func(it tomlItem) bool {
			return !it.header && it.at(append(slices.Clone(codexEntryPath), set.key)...)
		})
		if i < 0 {
			return nil, fmt.Errorf("its %s is not written as one value", set.key)
		}
		if items[i].comment {
			return nil, fmt.Errorf("its %s has a comment inside, which would be lost", set.key)
		}
		_, value, _ := strings.Cut(text, "= ")
		out = slices.Replace(slices.Clone(out), items[i].value, items[i].end, []byte(value)...)
		// Find everything again, now that offsets have moved.
		if items, err = tomlItems(out); err != nil {
			return nil, err
		}
	}
	servers[mcpServerName] = entry
	doc["mcp_servers"] = servers
	if len(missing) > 0 {
		if out, err = addToCodexEntry(out, items, exists, missing); err != nil {
			return nil, err
		}
	}
	return out, checkTOML(out, doc)
}

// addToCodexEntry adds the `key = value` texts to the entry, which exists or
// not.
func addToCodexEntry(data []byte, items []tomlItem, exists bool, missing []string) ([]byte, error) {
	header := "[" + strings.Join(codexEntryPath, ".") + "]"
	if !exists {
		if slices.ContainsFunc(items, func(it tomlItem) bool { return !it.header && it.at("mcp_servers") }) {
			return nil, errors.New("mcp_servers is an inline table")
		}
		lines := append([]string{header}, missing...)
		// One blank line before the entry, unless the document ends in one.
		if last := bytes.TrimRight(data, " \t\r\n"); len(last) > 0 && bytes.Count(data[len(last):], []byte("\n")) < 2 {
			lines = slices.Insert(lines, 0, "")
		}
		return insertLines(data, len(data), lines...), nil
	}

	for _, it := range items {
		if it.at(codexEntryPath...) && it.header && !it.array {
			return insertLines(data, lineEnd(data, it.end), missing...), nil
		}
		if it.at(codexEntryPath...) && !it.header && data[it.value] == '{' {
			text := " " + strings.Join(missing, ", ")
			if rest := bytes.TrimLeft(data[it.value+1:], " \t"); rest[0] == '}' {
				text += " "
			} else {
				text += ","
			}
			return slices.Insert(slices.Clone(data), it.value+1, []byte(text)...), nil
		}
	}
	// Dotted keys: write the new ones the way a sibling is written.
	for _, it := range items {
		if !it.header && !it.inline && it.within(codexEntryPath) && len(it.path) == len(codexEntryPath)+1 {
			prefix := string(data[lineStart(data, it.start):it.lastKey])
			lines := make([]string, len(missing))
			for i, m := range missing {
				lines[i] = prefix + m
			}
			return insertLines(data, lineEnd(data, it.end), lines...), nil
		}
	}
	// Only sub-tables, such as [mcp_servers.modalbox.env].
	for _, it := range items {
		if it.within(codexEntryPath) {
			if !it.inEntry {
				break
			}
			lines := append(append([]string{header}, missing...), "")
			return insertLines(data, lineStart(data, it.start), lines...), nil
		}
	}
	return nil, errors.New("it is not written as a table that can be added to")
}

// removeCodexEntry removes the modalbox entry, which exists, from data: its
// lines and what is between them. doc is data parsed, without the entry.
func removeCodexEntry(data []byte, doc map[string]any) ([]byte, error) {
	items, err := tomlItems(data)
	if err != nil {
		return nil, err
	}
	var out []byte
	kept := 0       // data up to here is in out, or removed
	removing := -1  // where the lines being removed start
	removedTo := -1 // and end
	for _, it := range items {
		if it.within(codexEntryPath) {
			if it.inline && removing < 0 {
				return nil, errors.New("mcp_servers is an inline table")
			}
			if removing < 0 {
				removing = lineStart(data, it.start)
			}
			if !it.inline {
				removedTo = lineEnd(data, it.end)
			}
		} else if removing >= 0 {
			out = append(out, data[kept:removing]...)
			kept, removing = removedTo, -1
		}
	}
	if removing >= 0 {
		out = append(out, data[kept:removing]...)
		kept = removedTo
	}
	out = append(out, data[kept:]...)
	return out, checkTOML(out, doc)
}

// checkTOML reports an error unless data holds exactly want. An mcp_servers
// that is empty is the same as none.
func checkTOML(data []byte, want map[string]any) error {
	got := map[string]any{}
	if err := toml.Unmarshal(data, &got); err != nil {
		return errors.New("the result would not be valid TOML")
	}
	for _, doc := range []map[string]any{got, want} {
		if servers, ok := doc["mcp_servers"].(map[string]any); ok && len(servers) == 0 {
			delete(doc, "mcp_servers")
		}
	}
	if !reflect.DeepEqual(got, want) {
		return errors.New("other settings would change too")
	}
	return nil
}

// codexByHand is the error for a file that setup does not change. It has no
// values from the file but the directories given to --allow-dir.
func codexByHand(target string, why error, todo string) error {
	return fmt.Errorf("%s was not changed, because modalbox's entry in it cannot be edited safely: %w. Edit the file yourself: %s", target, why, todo)
}

// codexSetByHand says how to register the server by hand; hasTable is whether
// there is an entry to change.
func codexSetByHand(hasTable bool, command string, reg registration) string {
	values := make([]string, 0, 2)
	for _, set := range []map[string]any{{"command": command}, {"args": mcpArgs(reg.allowDirs)}} {
		text, _ := toml.Marshal(set) // strings always encode
		values = append(values, strings.TrimSpace(string(text)))
	}
	if !hasTable {
		return fmt.Sprintf("in mcp_servers, set %s = { %s }", mcpServerName, strings.Join(values, ", "))
	}
	todo := fmt.Sprintf("in the %s entry of mcp_servers, set %s", mcpServerName, strings.Join(values, " and "))
	if n := len(reg.args) - len(mcpArgs(reg.allowDirs)); n > 0 {
		todo += fmt.Sprintf(", and keep your other arguments (%d)", n)
	}
	return todo
}
