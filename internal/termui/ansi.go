package termui

import (
	"strings"
	"unicode/utf8"
)

// TrimRightSpacesANSI removes trailing uncolored spaces, tabs, and carriage returns
// from a single line even when they are wrapped in foreground-only ANSI escape
// sequences (such as Glamour's `\x1b[38;5;252m \x1b[0m` right-padding). Spaces
// rendered with reverse video (SGR 7) or a background color (SGR 40-48/100-107)
// are visibly painted (e.g. a block cursor) and are preserved. If any ANSI
// sequence preceded the trimmed suffix, the result ends with an SGR reset so
// styles never bleed onto subsequent lines.
func TrimRightSpacesANSI(line string) string {
	if line == "" {
		return ""
	}

	lastVisibleEnd := 0
	hasANSI := false
	paintedSpace := false // true while reverse-video (7) or explicit background color is active
	n := len(line)

	for i := 0; i < n; {
		if line[i] == 0x1b {
			hasANSI = true
			next := skipANSISequence(line, i)
			paintedSpace = updatePaintedSpaceState(line[i:next], paintedSpace)
			i = next
			continue
		}
		r, size := utf8.DecodeRuneInString(line[i:])
		if (r != ' ' && r != '\t' && r != '\r') || (r == ' ' && paintedSpace) {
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

// updatePaintedSpaceState tracks whether an SGR sequence turns on/off attributes
// that make a space character visibly painted (reverse video or background color).
func updatePaintedSpaceState(seq string, current bool) bool {
	if len(seq) < 3 || seq[0] != 0x1b || seq[1] != '[' || seq[len(seq)-1] != 'm' {
		return current
	}
	params := seq[2 : len(seq)-1]
	if params == "" {
		return false // ESC[m == reset
	}
	parts := strings.Split(params, ";")
	state := current
	for idx := 0; idx < len(parts); idx++ {
		p := parts[idx]
		switch p {
		case "", "0", "27", "49":
			state = false
		case "7", "40", "41", "42", "43", "44", "45", "46", "47",
			"100", "101", "102", "103", "104", "105", "106", "107":
			state = true
		case "48":
			state = true
			// Skip 48;5;N or 48;2;R;G;B sub-parameters.
			if idx+1 < len(parts) && parts[idx+1] == "5" {
				idx += 2
			} else if idx+1 < len(parts) && parts[idx+1] == "2" {
				idx += 4
			}
		case "38":
			// Skip 38;5;N or 38;2;R;G;B foreground color parameters so e.g. 38;5;7 doesn't match SGR 7.
			if idx+1 < len(parts) && parts[idx+1] == "5" {
				idx += 2
			} else if idx+1 < len(parts) && parts[idx+1] == "2" {
				idx += 4
			}
		}
	}
	return state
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
