package httpsig

import (
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// The three headers are dictionaries (RFC 9651 §3.2). Of their values only two kinds occur here:
// lists of strings with parameters (Signature-Input) and byte sequences (Signature, Content-Digest).

type param struct {
	key   string
	value any // int64, string, or nil for a kind no signature parameter has
}

type member struct {
	key    string
	list   []string // nil unless the value is a list
	bytes  []byte   // nil unless it is a byte sequence
	params []param
}

// input reads a member of Signature-Input. created, expires, nonce, alg, keyid and tag are the
// parameters there are (RFC 9421 §2.3).
func (m member) input() (input, error) {
	if m.list == nil {
		return input{}, errors.New("its input is not a list of components")
	}
	for i, p := range m.params {
		ok := false
		switch p.key {
		case "created", "expires":
			_, ok = p.value.(int64)
		case "nonce", "alg", "keyid", "tag":
			_, ok = p.value.(string)
		default:
			return input{}, fmt.Errorf("this service does not know the parameter %q", p.key)
		}
		if !ok {
			return input{}, fmt.Errorf("the parameter %q has a value of another kind", p.key)
		}
		if slices.ContainsFunc(m.params[:i], func(q param) bool { return q.key == p.key }) {
			return input{}, fmt.Errorf("the parameter %q comes twice", p.key)
		}
	}
	return input{components: m.list, params: m.params}, nil
}

// quote serializes a string (RFC 9651 §4.1.6).
func quote(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

// parseDictionary reads a dictionary's members in their order, from all the lines of its header.
func parseDictionary(lines []string) ([]member, error) {
	p := &parser{s: strings.Trim(strings.Join(lines, ", "), " ")}
	var ms []member
	for p.s != "" {
		if len(ms) > 0 {
			p.spaces(" \t")
			if err := p.expect(','); err != nil {
				return nil, err
			}
			p.spaces(" \t")
		}
		m, err := p.member()
		if err != nil {
			return nil, err
		}
		if slices.ContainsFunc(ms, func(o member) bool { return o.key == m.key }) {
			return nil, fmt.Errorf("%q comes twice", m.key)
		}
		ms = append(ms, m)
	}
	return ms, nil
}

// parser reads from the front of s.
type parser struct{ s string }

func (p *parser) spaces(cutset string) { p.s = strings.TrimLeft(p.s, cutset) }

func (p *parser) expect(c byte) error {
	if p.s == "" || p.s[0] != c {
		return p.unexpected(string(c))
	}
	p.s = p.s[1:]
	return nil
}

func (p *parser) unexpected(want string) error {
	if p.s == "" {
		return fmt.Errorf("it ends where %s was expected", want)
	}
	return fmt.Errorf("%s was expected before %q", want, p.s[:min(len(p.s), 20)])
}

// until takes what is before the first byte that is not in a set.
func (p *parser) until(in func(c byte) bool) string {
	i := 0
	for i < len(p.s) && in(p.s[i]) {
		i++
	}
	t := p.s[:i]
	p.s = p.s[i:]
	return t
}

func digit(c byte) bool { return c >= '0' && c <= '9' }

func (p *parser) key() (string, error) {
	if p.s == "" || p.s[0] != '*' && (p.s[0] < 'a' || p.s[0] > 'z') {
		return "", p.unexpected("a name")
	}
	return p.until(func(c byte) bool { return c >= 'a' && c <= 'z' || digit(c) || strings.IndexByte("_-.*", c) >= 0 }), nil
}

func (p *parser) member() (member, error) {
	key, err := p.key()
	if err != nil {
		return member{}, err
	}
	m := member{key: key}
	if err := p.expect('='); err != nil {
		return member{}, err
	}
	switch {
	case strings.HasPrefix(p.s, "("):
		m.list, err = p.list()
	case strings.HasPrefix(p.s, ":"):
		m.bytes, err = p.bytes()
	default:
		err = p.unexpected("a list or a byte sequence")
	}
	if err == nil {
		m.params, err = p.params()
	}
	return m, err
}

// list reads a list of strings. One with parameters is refused: none of them means anything here.
func (p *parser) list() ([]string, error) {
	p.s = p.s[1:]
	out := []string{}
	for {
		p.spaces(" ")
		if strings.HasPrefix(p.s, ")") {
			p.s = p.s[1:]
			return out, nil
		}
		s, err := p.str()
		if err != nil {
			return nil, err
		}
		switch {
		case strings.HasPrefix(p.s, ";"):
			return nil, fmt.Errorf("this service takes no parameters on a component (%q)", s)
		case p.s != "" && p.s[0] != ' ' && p.s[0] != ')':
			return nil, p.unexpected("a space")
		}
		out = append(out, s)
	}
}

func (p *parser) params() ([]param, error) {
	var ps []param
	for strings.HasPrefix(p.s, ";") {
		p.s = p.s[1:]
		p.spaces(" ")
		key, err := p.key()
		if err != nil {
			return nil, err
		}
		q := param{key: key}
		if strings.HasPrefix(p.s, "=") {
			p.s = p.s[1:]
			switch {
			case strings.HasPrefix(p.s, `"`):
				q.value, err = p.str()
			case p.s != "" && (digit(p.s[0]) || p.s[0] == '-'):
				q.value, err = p.integer()
			case strings.HasPrefix(p.s, ":"):
				_, err = p.bytes()
			default: // a token, a boolean or a date
				if p.until(func(c byte) bool { return c > ' ' && c != ',' && c != ';' }) == "" {
					err = p.unexpected("a value")
				}
			}
			if err != nil {
				return nil, err
			}
		}
		ps = append(ps, q)
	}
	return ps, nil
}

func (p *parser) str() (string, error) {
	if err := p.expect('"'); err != nil {
		return "", err
	}
	var b strings.Builder
	for i := 0; i < len(p.s); i++ {
		switch c := p.s[i]; {
		case c == '"':
			p.s = p.s[i+1:]
			return b.String(), nil
		case c == '\\':
			if i++; i == len(p.s) || p.s[i] != '"' && p.s[i] != '\\' {
				return "", errors.New(`a \ in a string stands before " or \ only`)
			}
			b.WriteByte(p.s[i])
		case c < 0x20 || c > 0x7e:
			return "", errors.New("a string holds printable ASCII only")
		default:
			b.WriteByte(c)
		}
	}
	return "", errors.New("a string does not end")
}

func (p *parser) integer() (int64, error) {
	neg := strings.HasPrefix(p.s, "-")
	if neg {
		p.s = p.s[1:]
	}
	d := p.until(digit)
	if d == "" || len(d) > 15 || strings.HasPrefix(p.s, ".") {
		return 0, errors.New("a number is a whole one of up to 15 digits")
	}
	n, err := strconv.ParseInt(d, 10, 64)
	if neg {
		n = -n
	}
	return n, err
}

func (p *parser) bytes() ([]byte, error) {
	p.s = p.s[1:]
	text, rest, ok := strings.Cut(p.s, ":")
	if !ok {
		return nil, errors.New("a byte sequence does not end: it stands between two colons")
	}
	p.s = rest
	b, err := base64.StdEncoding.DecodeString(text)
	if err != nil {
		return nil, errors.New("a byte sequence is not base64")
	}
	if b == nil {
		b = []byte{}
	}
	return b, nil
}
