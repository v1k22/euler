package termui

import (
	"strings"
	"unicode/utf8"
)

// TrimRightSpacesANSI removes trailing spaces, tabs, and carriage returns from
// a single line even when they are wrapped in ANSI escape sequences (such as
// Glamour's `\x1b[38;5;252m \x1b[0m` right-padding). If any ANSI sequence
// preceded the trimmed suffix, it ensures the line ends with an SGR reset so
// styles never bleed onto subsequent lines. Whitespace-only lines become "".
func TrimRightSpacesANSI(line string) string {
	if line == "" {
		return ""
	}

	lastVisibleEnd := 0
	hasANSI := false
	n := len(line)

	for i := 0; i < n; {
		if line[i] == 0x1b {
			hasANSI = true
			i = skipANSISequence(line, i)
			continue
		}
		r, size := utf8.DecodeRuneInString(line[i:])
		if r != ' ' && r != '\t' && r != '\r' {
			lastVisibleEnd = i + size
		}
		i += size
	}

	if lastVisibleEnd == 0 {
		return ""
	}
	if lastVisibleEnd == n {
		return line
	}

	rest := line[lastVisibleEnd:]
	// Preserve an immediate SGR reset right after the last visible character.
	if strings.HasPrefix(rest, "\x1b[0m") {
		return line[:lastVisibleEnd+4]
	}
	if strings.HasPrefix(rest, "\x1b[m") {
		return line[:lastVisibleEnd+3]
	}
	if hasANSI {
		return line[:lastVisibleEnd] + "\x1b[0m"
	}
	return line[:lastVisibleEnd]
}

// TrimLinesRightSpacesANSI applies TrimRightSpacesANSI to every line in s.
func TrimLinesRightSpacesANSI(s string) string {
	if s == "" {
		return ""
	}
	lines := strings.Split(s, "\n")
	for i, ln := range lines {
		lines[i] = TrimRightSpacesANSI(ln)
	}
	return strings.Join(lines, "\n")
}

// skipANSISequence advances past a single CSI, OSC, or 2-byte ESC sequence starting at i.
func skipANSISequence(s string, i int) int {
	n := len(s)
	if i+1 >= n {
		return n
	}
	switch s[i+1] {
	case '[': // CSI: ESC [ params intermediates final(0x40..0x7E)
		j := i + 2
		for j < n {
			b := s[j]
			j++
			if b >= 0x40 && b <= 0x7E {
				return j
			}
		}
		return n
	case ']': // OSC: ESC ] ... (BEL | ESC \)
		j := i + 2
		for j < n {
			if s[j] == 0x07 {
				return j + 1
			}
			if s[j] == 0x1b && j+1 < n && s[j+1] == '\\' {
				return j + 2
			}
			j++
		}
		return n
	default:
		return i + 2
	}
}
