package generic

import (
	"strconv"
	"strings"
	"unicode/utf8"
)

// parseJS reads the JavaScript literal (or JSON value) at the start of s.
// Player configurations in pages are rarely valid JSON: keys are unquoted
// and some values are expressions, which come back as nil. ok is false if s
// does not start with a complete literal.
func parseJS(s string) (v any, ok bool) {
	p := &jsParser{s: s}
	v = p.value(0)
	return v, !p.bad
}

type jsParser struct {
	s   string
	i   int
	bad bool
}

func (p *jsParser) space() {
	for p.i < len(p.s) {
		switch rest := p.s[p.i:]; {
		case strings.HasPrefix(rest, "//"):
			n := strings.IndexByte(rest, '\n')
			if n < 0 {
				n = len(rest)
			}
			p.i += n
		case strings.HasPrefix(rest, "/*"):
			n := strings.Index(rest, "*/")
			if n < 0 {
				p.bad = true
				p.i = len(p.s)
				return
			}
			p.i += n + 2
		case rest[0] <= ' ':
			p.i++
		default:
			return
		}
	}
}

func (p *jsParser) peek() byte {
	if p.i < len(p.s) {
		return p.s[p.i]
	}
	p.bad = true
	return 0
}

func (p *jsParser) value(depth int) any {
	if p.space(); depth > 100 {
		p.bad = true
	}
	if p.bad {
		return nil
	}
	var v any
	switch c := p.peek(); c {
	case '{':
		v = p.object(depth)
	case '[':
		v = p.array(depth)
	case '"', '\'', '`':
		v = p.str()
	default:
		start := p.i
		p.expression()
		switch word := strings.TrimSpace(p.s[start:p.i]); word {
		case "true", "!0":
			return true
		case "false", "!1":
			return false
		default:
			if n, err := strconv.ParseFloat(word, 64); err == nil {
				return n
			}
			return nil
		}
	}
	if depth > 0 && !p.bad {
		p.space()
		if c := p.peek(); c != ',' && c != '}' && c != ']' {
			p.expression() // an operator follows: not a plain literal
			return nil
		}
	}
	return v
}

// expression skips to the end of an expression: the next comma or closing
// bracket outside any nesting.
func (p *jsParser) expression() {
	depth := 0
	for p.i < len(p.s) {
		switch c := p.s[p.i]; c {
		case '"', '\'', '`':
			p.str()
			continue
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			if depth == 0 {
				return
			}
			depth--
		case ',', ';':
			if depth == 0 {
				return
			}
		}
		p.i++
	}
	p.bad = true
}

func (p *jsParser) object(depth int) map[string]any {
	out := make(map[string]any)
	p.i++
	for {
		p.space()
		var key string
		switch c := p.peek(); {
		case p.bad:
			return nil
		case c == '}':
			p.i++
			return out
		case c == ',':
			p.i++
			continue
		case c == '"' || c == '\'':
			key = p.str()
		default:
			start := p.i
			for p.i < len(p.s) && !strings.ContainsRune(":,}({ \t\r\n", rune(p.s[p.i])) {
				p.i++
			}
			if key = p.s[start:p.i]; key == "" {
				p.bad = true
				return nil
			}
		}
		p.space()
		if p.peek() != ':' { // shorthand property, spread or method
			for p.i < len(p.s) && p.s[p.i] != ',' && p.s[p.i] != '}' {
				if c := p.s[p.i]; c == '(' || c == '{' {
					p.i++
					depthBefore := p.i
					p.skipNested()
					if p.i == depthBefore {
						p.bad = true
						return nil
					}
					continue
				}
				p.i++
			}
			continue
		}
		p.i++
		out[key] = p.value(depth + 1)
	}
}

// skipNested skips past the bracket that closes the one just opened.
func (p *jsParser) skipNested() {
	for !p.bad {
		p.expression()
		if p.i >= len(p.s) {
			return
		}
		c := p.s[p.i]
		p.i++
		if c != ',' && c != ';' {
			return
		}
	}
}

func (p *jsParser) array(depth int) []any {
	var out []any
	p.i++
	for {
		p.space()
		switch c := p.peek(); {
		case p.bad:
			return nil
		case c == ']':
			p.i++
			return out
		case c == ',':
			p.i++
		case c == '}' || c == ')' || c == ';':
			p.bad = true
			return nil
		default:
			out = append(out, p.value(depth+1))
		}
	}
}

func (p *jsParser) str() string {
	quote := p.s[p.i]
	p.i++
	start := p.i
	for p.i < len(p.s) {
		switch p.s[p.i] {
		case '\\':
			p.i++
		case quote:
			s := p.s[start:p.i]
			p.i++
			return unescapeJS(s)
		}
		p.i++
	}
	p.i = len(p.s)
	p.bad = true
	return ""
}

// unescapeJS resolves the escapes of a JavaScript string.
func unescapeJS(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' || i+1 == len(s) {
			b.WriteByte(s[i])
			continue
		}
		i++
		hex := 0
		switch c := s[i]; c {
		case 'n':
			b.WriteByte('\n')
		case 't':
			b.WriteByte('\t')
		case 'r', 'b', 'f', '\n':
		case 'u':
			hex = 4
		case 'x':
			hex = 2
		default:
			b.WriteByte(c)
		}
		if hex > 0 && i+hex < len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+1+hex], 16, 32); err == nil {
				r := rune(n)
				if !utf8.ValidRune(r) { // half of a surrogate pair (emoji)
					r = -1
				}
				if r >= 0 {
					b.WriteRune(r)
				}
				i += hex
			}
		}
	}
	return b.String()
}
