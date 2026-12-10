package terminalmath

import "strings"

// normalizeMath rewrites the LaTeX that termtex does not understand into an
// equivalent form it does, before expansion:
//
//   - \[ ... \] becomes $$ ... $$ and \( ... \) becomes $ ... $, the
//     delimiters many models prefer. An inline \( ... \) must close on the
//     same line; neither form is rewritten when empty or holding a dollar.
//   - \binom, \tbinom and \dbinom inside math become a pmatrix column, which
//     termtex draws as a parenthesised binomial.
//
// Fenced code blocks and inline code spans are copied unchanged, as is text
// outside math. Anything unclosed is left as it was.
func normalizeMath(input string) string {
	if !strings.Contains(input, `\`) {
		return input
	}

	lines := strings.Split(input, "\n")
	out := make([]string, 0, len(lines))
	var prose []string
	flush := func() {
		if len(prose) > 0 {
			out = append(out, normalizeProse(strings.Join(prose, "\n")))
			prose = nil
		}
	}

	inFence := false
	var fenceChar byte
	fenceLen := 0
	for _, line := range lines {
		trimmed := strings.TrimLeft(line, " ")
		if fc, fl := fenceRun(trimmed); fl >= 3 {
			rest := strings.TrimSpace(trimmed[fl:])
			switch {
			case !inFence:
				flush()
				inFence, fenceChar, fenceLen = true, fc, fl
				out = append(out, line)
				continue
			case fc == fenceChar && fl >= fenceLen && rest == "":
				inFence = false
				out = append(out, line)
				continue
			}
		}
		if inFence {
			out = append(out, line)
			continue
		}
		prose = append(prose, line)
	}
	flush()
	return strings.Join(out, "\n")
}

// normalizeProse rewrites delimiters and binomials in text that holds no
// fenced code. Inline code spans are copied unchanged.
func normalizeProse(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		switch c := s[i]; {
		case c == '`':
			n := 1
			for i+n < len(s) && s[i+n] == '`' {
				n++
			}
			end := i + n
			if j := strings.Index(s[end:], s[i:i+n]); j >= 0 {
				end += j + n
			}
			b.WriteString(s[i:end])
			i = end

		case c == '\\' && i+1 < len(s):
			open, closer, wrap := s[i+1], "", ""
			switch open {
			case '[':
				closer, wrap = `\]`, "$$"
			case '(':
				closer, wrap = `\)`, "$"
			}
			if closer != "" {
				if j := strings.Index(s[i+2:], closer); j >= 0 {
					inner := s[i+2 : i+2+j]
					if strings.TrimSpace(inner) != "" && !strings.Contains(inner, "$") &&
						(open == '[' || !strings.Contains(inner, "\n")) {
						b.WriteString(wrap + rewriteBinomials(inner) + wrap)
						i += 2 + j + len(closer)
						continue
					}
				}
			}
			b.WriteString(s[i : i+2])
			i += 2

		case c == '$':
			delim := "$"
			if i+1 < len(s) && s[i+1] == '$' {
				delim = "$$"
			}
			start := i + len(delim)
			end := -1
			if delim == "$$" {
				if j := strings.Index(s[start:], "$$"); j >= 0 {
					end = start + j
				}
			} else {
				for k := start; k < len(s) && s[k] != '\n'; k++ {
					if s[k] == '\\' {
						k++
						continue
					}
					if s[k] == '$' {
						end = k
						break
					}
				}
			}
			if end < 0 {
				b.WriteString(delim)
				i = start
				continue
			}
			b.WriteString(delim + rewriteBinomials(s[start:end]) + delim)
			i = end + len(delim)

		default:
			b.WriteByte(c)
			i++
		}
	}
	return b.String()
}

// rewriteBinomials replaces \binom{a}{b}, \tbinom{a}{b} and \dbinom{a}{b} in
// math source with \begin{pmatrix} a \\ b \end{pmatrix}. A command without
// two brace groups is left as it was.
func rewriteBinomials(math string) string {
	if !strings.Contains(math, "binom") {
		return math
	}
	var b strings.Builder
	for i := 0; i < len(math); {
		if math[i] != '\\' {
			b.WriteByte(math[i])
			i++
			continue
		}
		j := i + 1
		for j < len(math) && isLetter(math[j]) {
			j++
		}
		if name := math[i+1 : j]; name == "binom" || name == "tbinom" || name == "dbinom" {
			if top, next, ok := braceGroup(math, j); ok {
				if bottom, end, ok := braceGroup(math, next); ok {
					b.WriteString(`\begin{pmatrix} ` + top + ` \\ ` + bottom + ` \end{pmatrix}`)
					i = end
					continue
				}
			}
		}
		if j == i+1 && j < len(math) {
			j++ // a non-letter escape such as \\ or \{
		}
		b.WriteString(math[i:j])
		i = j
	}
	return b.String()
}

// braceGroup reads a balanced {...} group starting at pos, after optional
// spaces. It returns the group's content and the index just past it.
func braceGroup(s string, pos int) (string, int, bool) {
	for pos < len(s) && s[pos] == ' ' {
		pos++
	}
	if pos >= len(s) || s[pos] != '{' {
		return "", pos, false
	}
	depth := 0
	for k := pos; k < len(s); k++ {
		switch s[k] {
		case '\\':
			k++
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return s[pos+1 : k], k + 1, true
			}
		}
	}
	return "", pos, false
}

func isLetter(c byte) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }
