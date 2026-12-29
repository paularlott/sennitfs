package tree

import (
	"fmt"
	"regexp"
	"strings"
)

// Filter says what is left out of a copy, by rsync's rules for --exclude.
type Filter []rule

type rule struct {
	dirs bool // only folders
	name bool // it is about the last part of a path alone
	re   *regexp.Regexp
}

// Exclude adds a pattern:
//
//   - one with a "/" in it, but for the end, or a "**" is compared with the end
//     of the path below the folder that is copied, or with all of it if it begins
//     with "/". Another is compared with the name.
//   - "*" is anything but "/", "**" anything, "?" one character, and [a-z] one of
//     those.
//   - "/" at the end is for folders only.
func (f *Filter) Exclude(pattern string) error {
	if len(pattern) > 1024 || strings.Count(pattern, "**") > 8 {
		return fmt.Errorf("exclude %.40q...: too long, or too many ** in it", pattern)
	}
	p := pattern
	var r rule
	for _, end := range []string{"/***", "/"} { // "***" is a folder and all in it, which goes with it
		if q, ok := strings.CutSuffix(p, end); ok {
			p, r.dirs = q, true
			break
		}
	}
	rest, anchored := strings.CutPrefix(p, "/")
	if strings.Contains(p, "***") {
		return fmt.Errorf("exclude %q: *** can only be at the end, after a /", pattern)
	}
	wild := strings.ContainsAny(pattern, "*?[") // else a backslash is one
	if !anchored {
		rest = strings.TrimPrefix(rest, "**/") // it is at any depth without
	}
	if rest == "" {
		return fmt.Errorf("exclude %q: nothing to compare with", pattern)
	}
	r.name = !anchored && !strings.Contains(p, "/") && !strings.Contains(p, "**")
	re, err := translate(rest, wild)
	if err != nil {
		return fmt.Errorf("exclude %q: %w", pattern, err)
	}
	begin := "(?s)^"
	if !anchored && !r.name {
		begin = "(?s)(?:^|/)"
	}
	if r.re, err = regexp.Compile(begin + "(?:" + re + ")$"); err != nil {
		return fmt.Errorf("exclude %q: %w", pattern, err)
	}
	*f = append(*f, r)
	return nil
}

// Patterns are those in a file for --exclude-from: one on each line, but for
// empty ones and those that begin with "#" or ";".
func Patterns(text string) (out []string, err error) {
	for n, l := range strings.Split(text, "\n") {
		l = strings.TrimSuffix(l, "\r")
		if l == "" || l[0] == '#' || l[0] == ';' {
			continue
		}
		l = strings.TrimPrefix(l, "- ")
		if strings.HasPrefix(l, "+ ") {
			return nil, fmt.Errorf("line %d: %q includes, and only excluding is possible", n+1, l)
		}
		if err := new(Filter).Exclude(l); err != nil {
			return nil, fmt.Errorf("line %d: %w", n+1, err)
		}
		out = append(out, l)
	}
	return out, nil
}

// Out says whether something is left out. path is that below the folder copied.
func (f Filter) Out(path string, dir bool) bool {
	name := path[strings.LastIndexByte(path, '/')+1:]
	for _, r := range f {
		if r.dirs && !dir {
			continue
		}
		s := path
		if r.name {
			s = name
		}
		if r.re.MatchString(s) {
			return true
		}
	}
	return false
}

func translate(p string, wild bool) (string, error) {
	var b strings.Builder
	for i := 0; i < len(p); {
		switch c := p[i]; {
		case c == '*':
			n := i
			for i < len(p) && p[i] == '*' {
				i++
			}
			if i-n > 1 {
				b.WriteString(".*")
			} else {
				b.WriteString("[^/]*")
			}
			continue
		case c == '?':
			b.WriteString("[^/]")
		case c == '[':
			end, err := class(&b, p[i:])
			if err != nil {
				return "", err
			}
			i += end
			continue
		case c == '\\' && wild:
			if i++; i == len(p) {
				return "", fmt.Errorf("a \\ at the end")
			}
			fallthrough
		default:
			n := i + 1
			for n < len(p) && p[n]&0xC0 == 0x80 { // the rest of the character
				n++
			}
			b.WriteString(regexp.QuoteMeta(p[i:n]))
			i = n
			continue
		}
		i++
	}
	return b.String(), nil
}

// class translates one [...] and says how long it is.
func class(b *strings.Builder, p string) (int, error) {
	i := 1
	not := i < len(p) && (p[i] == '!' || p[i] == '^')
	if not {
		i++
	}
	var in strings.Builder
	for first := true; ; first = false {
		if i >= len(p) {
			return 0, fmt.Errorf("a [ without its ]")
		}
		if p[i] == ']' && !first {
			break
		}
		if strings.HasPrefix(p[i:], "[:") {
			if n := strings.Index(p[i:], ":]"); n > 0 {
				in.WriteString(p[i : i+n+2])
				i += n + 2
				continue
			}
		}
		if p[i] == '\\' {
			if i++; i >= len(p) {
				return 0, fmt.Errorf("a [ without its ]")
			}
		} else if p[i] == '-' && !first && i+1 < len(p) && p[i+1] != ']' {
			in.WriteByte('-') // a range
			i++
			continue
		}
		if strings.IndexByte(`\]^-[&~`, p[i]) >= 0 {
			in.WriteByte('\\')
		}
		in.WriteByte(p[i])
		i++
	}
	if not {
		b.WriteString("[^/" + in.String() + "]")
	} else {
		b.WriteString("[" + in.String() + "]")
	}
	return i + 1, nil
}
