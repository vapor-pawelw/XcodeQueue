package install

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"
)

type jsonNode struct {
	value  any
	fields map[string]*jsonNode
	// Array boundaries allow removing one hook without rewriting neighboring
	// entries, whitespace, or numbers in a user's settings.
	bounds []int
	last   int // After the opening delimiter or the last entry.
	close  int // At the closing delimiter.
}

func parseJSON(content []byte) (*jsonNode, error) {
	if !utf8.Valid(content) {
		return nil, fmt.Errorf("invalid UTF-8")
	}
	decoder := json.NewDecoder(bytes.NewReader(content))
	decoder.UseNumber()
	node, err := readJSONNode(decoder)
	if err != nil {
		return nil, err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, fmt.Errorf("unexpected content after JSON value")
	}
	return node, nil
}

func readJSONNode(decoder *json.Decoder) (*jsonNode, error) {
	token, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	node := &jsonNode{value: token, last: int(decoder.InputOffset())}
	switch token {
	case json.Delim('{'):
		object := make(map[string]any)
		node.fields = make(map[string]*jsonNode)
		for decoder.More() {
			key, err := decoder.Token()
			if err != nil {
				return nil, err
			}
			name, ok := key.(string)
			if !ok {
				return nil, fmt.Errorf("expected a JSON object key")
			}
			if _, duplicate := object[name]; duplicate {
				return nil, fmt.Errorf("duplicate JSON object key %q", name)
			}
			child, err := readJSONNode(decoder)
			if err != nil {
				return nil, err
			}
			node.fields[name], object[name] = child, child.value
			node.last = int(decoder.InputOffset())
		}
		node.value = object
	case json.Delim('['):
		list := []any{}
		node.bounds = []int{node.last}
		for decoder.More() {
			child, err := readJSONNode(decoder)
			if err != nil {
				return nil, err
			}
			list = append(list, child.value)
			node.last = int(decoder.InputOffset())
			node.bounds = append(node.bounds, node.last)
		}
		node.value = list
	default:
		if _, delimiter := token.(json.Delim); delimiter {
			return nil, fmt.Errorf("unexpected JSON delimiter %q", token)
		}
		return node, nil
	}
	if _, err := decoder.Token(); err != nil {
		return nil, err
	}
	node.close = int(decoder.InputOffset()) - 1
	return node, nil
}

func editJSON(content []byte, jsonc bool, edits []configEdit) ([]byte, string, error) {
	changed := false
	for _, edit := range edits {
		parsed := content
		var trailing map[int]bool
		var err error
		if jsonc {
			parsed, trailing, err = normalizeJSONC(content)
		}
		var node *jsonNode
		if err == nil {
			node, err = parseJSON(parsed)
		}
		if err != nil {
			format := "JSON"
			if jsonc {
				format = "JSONC"
			}
			return nil, fmt.Sprintf("invalid %s config: %v", format, err), nil
		}
		document, ok := node.value.(map[string]any)
		if !ok {
			return nil, "config root must be an object", nil
		}
		add, conflict := edit.insertion(document)
		if conflict != "" {
			return nil, conflict, nil
		}
		if add == nil {
			continue
		}
		for _, key := range add.container {
			node = node.fields[key]
		}
		content, err = spliceJSON(content, node, *add, trailing[node.close])
		if err != nil {
			return nil, "", err
		}
		changed = true
	}
	if !changed {
		return nil, "", nil
	}
	return content, "", nil
}

func spliceJSON(content []byte, node *jsonNode, add insertion, trailingComma bool) ([]byte, error) {
	lineStart := bytes.LastIndexByte(content[:node.close], '\n') + 1
	closingIndent := string(content[lineStart:node.close])
	offset := node.close
	before, after := " ", " "
	var value []byte
	var err error
	if lineStart >= node.last && strings.Trim(closingIndent, "\t ") == "" {
		offset = lineStart
		before, after = closingIndent+"  ", "\n"
		value, err = json.MarshalIndent(add.value, before, "  ")
		if lineStart > 1 && content[lineStart-2] == '\r' {
			value = bytes.ReplaceAll(value, []byte("\n"), []byte("\r\n"))
			after = "\r\n"
		}
	} else {
		value, err = json.Marshal(add.value)
	}
	if err != nil {
		return nil, err
	}

	var out bytes.Buffer
	out.Write(content[:node.last])
	var nonempty bool
	switch container := node.value.(type) {
	case map[string]any:
		nonempty = len(container) > 0
	case []any:
		nonempty = len(container) > 0
	}
	if nonempty && !trailingComma {
		out.WriteByte(',')
	}
	out.Write(content[node.last:offset])
	out.WriteString(before)
	if !add.array {
		key, err := json.Marshal(add.key)
		if err != nil {
			return nil, err
		}
		out.Write(key)
		out.WriteString(": ")
	}
	out.Write(value)
	if trailingComma {
		out.WriteByte(',')
	}
	out.WriteString(after)
	out.Write(content[offset:])
	return out.Bytes(), nil
}

// normalizeJSONC replaces comments and trailing commas with spaces so the
// standard JSON parser can validate the result and retain the original offsets.
func normalizeJSONC(content []byte) ([]byte, map[int]bool, error) {
	parsed := bytes.Clone(content)
	trailing := make(map[int]bool)
	var previous byte
	pendingComma := -1
	for index := 0; index < len(content); {
		if bytes.HasPrefix(content[index:], []byte("//")) {
			end := index + 2
			for end < len(content) && content[end] != '\n' && content[end] != '\r' {
				end++
			}
			blank(parsed[index:end])
			index = end
			continue
		}
		if bytes.HasPrefix(content[index:], []byte("/*")) {
			length := bytes.Index(content[index+2:], []byte("*/"))
			if length < 0 {
				return nil, nil, fmt.Errorf("unterminated block comment")
			}
			end := index + 2 + length + 2
			blank(parsed[index:end])
			index = end
			continue
		}
		current := content[index]
		if current == ' ' || current == '\t' || current == '\n' || current == '\r' {
			index++
			continue
		}
		if pendingComma >= 0 && (current == ']' || current == '}') {
			parsed[pendingComma] = ' '
			trailing[index] = true
		}
		pendingComma = -1
		if current == ',' && previous != 0 && previous != '[' && previous != '{' && previous != ',' {
			pendingComma = index
		}
		previous = current
		if current == '"' {
			index = endJSONString(content, index)
		} else {
			index++
		}
	}
	return parsed, trailing, nil
}

func endJSONString(content []byte, start int) int {
	for index := start + 1; index < len(content); index++ {
		switch content[index] {
		case '"':
			return index + 1
		case '\\':
			index++
		}
	}
	return len(content)
}

func blank(content []byte) {
	for index, char := range content {
		if char != '\n' && char != '\r' {
			content[index] = ' '
		}
	}
}
