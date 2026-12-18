package history

import "encoding/json"

const maxJSONDepth = 64

// The gateway client parses the answer first. Scan the original text once
// because JSON decoding hides duplicate names. Only decode escaped names.
func memberProblem(body string) string {
	const invalid = "is not JSON that the tool can scan"
	if body == "" {
		return "has no body text that the tool can check"
	}
	type frame struct {
		object bool
		names  map[string]struct{}
	}
	var open [maxJSONDepth]frame
	depth := 0
	var expectName, closed bool
	for i := 0; i < len(body); i++ {
		ch := body[i]
		if closed && ch != ' ' && ch != '\t' && ch != '\n' && ch != '\r' {
			return invalid
		}
		switch ch {
		case '"':
			end, escaped := i+1, false
			for ; end < len(body) && body[end] != '"'; end++ {
				if body[end] == '\\' {
					escaped = true
					end++
				}
			}
			if end >= len(body) {
				return invalid
			}
			if expectName {
				name := body[i+1 : end]
				if escaped && json.Unmarshal([]byte(body[i:end+1]), &name) != nil {
					return invalid
				}
				f := &open[depth-1]
				if _, duplicate := f.names[name]; duplicate {
					return "names a member twice in one object"
				}
				if f.names == nil {
					f.names = make(map[string]struct{})
				}
				f.names[name] = struct{}{}
				expectName = false
			}
			i = end
		case '{', '[':
			if depth == maxJSONDepth {
				return "nests deeper than 64 levels"
			}
			expectName = ch == '{'
			open[depth] = frame{object: expectName}
			depth++
		case '}', ']':
			if depth == 0 || (ch == '}') != open[depth-1].object {
				return invalid
			}
			depth--
			open[depth] = frame{}
			closed = depth == 0
			expectName = false
		case ',':
			expectName = depth > 0 && open[depth-1].object
		}
	}
	if depth != 0 {
		return invalid
	}
	return ""
}
