package proxy

import (
	"bytes"
	"encoding/json"
)

func stringEnd(body []byte, i int) (int, bool) {
	// IndexByte uses the optimized byte search on long plain-text prompts.
	for i++; i < len(body); i++ {
		n := bytes.IndexByte(body[i:], '"')
		if n < 0 {
			break
		}
		i += n
		start := i
		for start > 0 && body[start-1] == '\\' {
			start--
		}
		if (i-start)%2 == 0 {
			return i + 1, true
		}
	}
	return len(body), false
}

func scanString(body []byte, i int) (string, int, bool) {
	if i >= len(body) || body[i] != '"' {
		return "", i, false
	}
	for j := i + 1; j < len(body); j++ {
		switch body[j] {
		case '"':
			return string(body[i+1 : j]), j + 1, true
		case '\\':
			end, ok := stringEnd(body, i)
			if !ok {
				return "", end, false
			}
			var v string
			err := json.Unmarshal(body[i:end], &v)
			return v, end, err == nil
		}
	}
	return "", i, false
}

// skipValue returns the index just past the JSON value starting at i.
func skipValue(body []byte, i int) (int, bool) {
	if i >= len(body) {
		return i, false
	}
	switch body[i] {
	case '"':
		e, ok := stringEnd(body, i)
		return e, ok
	case '{', '[':
		open, close := body[i], byte('}')
		if open == '[' {
			close = ']'
		}
		depth := 0
		for i < len(body) {
			switch body[i] {
			case '"':
				e, ok := stringEnd(body, i)
				if !ok {
					return e, false
				}
				i = e
				continue
			case open:
				depth++
			case close:
				depth--
				if depth == 0 {
					return i + 1, true
				}
			}
			i++
		}
		return i, false
	default: // number, true, false, null
		for i < len(body) {
			c := body[i]
			if c == ',' || c == '}' || c == ']' || c == ' ' || c == '\t' || c == '\n' || c == '\r' {
				return i, true
			}
			i++
		}
		return i, true
	}
}

// patchModel returns a new body with the model value token replaced by newName.
// vStart/vEnd delimit the quoted token in the original body.
func patchModel(body []byte, vStart, vEnd int, newName string) []byte {
	quoted, _ := json.Marshal(newName)
	out := make([]byte, 0, vStart+len(quoted)+len(body)-vEnd)
	out = append(out, body[:vStart]...)
	out = append(out, quoted...)
	out = append(out, body[vEnd:]...)
	return out
}

// routingFields walks a validated JSON object once. Ambiguous routing fields
// are rejected so the client and upstream always agree on the selected model.
type routingFields struct {
	model      string
	start, end int
	stream     bool
}

func parseRouting(body []byte) (routingFields, bool) {
	var fields routingFields
	if !json.Valid(body) {
		return fields, false
	}
	skip := func(i int) int {
		for i < len(body) && body[i] <= ' ' {
			i++
		}
		return i
	}
	i := skip(0)
	if body[i] != '{' {
		return fields, false
	}
	seenStream := false
	for i = skip(i + 1); body[i] != '}'; {
		key, kend, ok := scanString(body, i)
		if !ok {
			return fields, false
		}
		i = skip(skip(kend) + 1)
		end, ok := skipValue(body, i)
		if !ok {
			return fields, false
		}
		switch key {
		case "model":
			if fields.start != 0 {
				return fields, false
			}
			fields.model, _, ok = scanString(body, i)
			if !ok || fields.model == "" {
				return fields, false
			}
			fields.start, fields.end = i, end
		case "stream":
			if seenStream {
				return fields, false
			}
			seenStream = true
			switch string(body[i:end]) {
			case "true":
				fields.stream = true
			case "false", "null":
			default:
				return fields, false
			}
		}
		i = skip(end)
		if body[i] == ',' {
			i = skip(i + 1)
		}
	}
	return fields, fields.start != 0
}
