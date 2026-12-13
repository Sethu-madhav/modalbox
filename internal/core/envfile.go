package core

import (
	"fmt"
	"io"
	"os"
	"regexp"
	"sort"
	"strings"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

const reservedEnvPrefix = "MODALBOX_"

var envKeyRegexp = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// ParseEnvFile reads and parses a dotenv-style file from disk.
func ParseEnvFile(path string) (map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open env file %q: %w", path, err)
	}
	defer f.Close()

	vars, err := ParseEnvReader(f)
	if err != nil {
		return nil, fmt.Errorf("parse env file %q: %w", path, err)
	}
	return vars, nil
}

// ParseEnvReader parses dotenv-style KEY=VALUE entries from r.
//
// Supported syntax:
//   - KEY=VALUE and `export KEY=VALUE`
//   - Blank lines and `#` comment lines
//   - Single-quoted values ('...') preserved literally (no escape processing)
//   - Double-quoted values ("...") supporting \n, \r, \t, \", and \\ escapes
//   - Inline `#` comments outside quotes (preceded by whitespace or after a closing quote)
//
// Keys must match ^[A-Za-z_][A-Za-z0-9_]*$ and must not use the reserved MODALBOX_* prefix.
func ParseEnvReader(r io.Reader) (map[string]string, error) {
	if r == nil {
		return map[string]string{}, nil
	}
	raw, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("read env input: %w", err)
	}

	src := strings.TrimPrefix(string(raw), "\xef\xbb\xbf") // Strip optional UTF-8 BOM.
	vars := make(map[string]string)

	pos := 0
	line := 1
	n := len(src)

	for pos < n {
		// Skip leading horizontal whitespace.
		for pos < n && (src[pos] == ' ' || src[pos] == '\t') {
			pos++
		}
		if pos >= n {
			break
		}
		// Blank line.
		if src[pos] == '\n' || src[pos] == '\r' {
			pos, line = consumeLineEnding(src, pos, line)
			continue
		}
		// Full-line comment.
		if src[pos] == '#' {
			pos = skipToEOL(src, pos)
			pos, line = consumeLineEnding(src, pos, line)
			continue
		}

		entryLine := line

		// Optional `export` prefix followed by horizontal whitespace.
		if strings.HasPrefix(src[pos:], "export") {
			after := pos + len("export")
			if after < n && (src[after] == ' ' || src[after] == '\t') {
				pos = after
				for pos < n && (src[pos] == ' ' || src[pos] == '\t') {
					pos++
				}
			}
		}

		// Parse key up to '=' or end of line.
		keyStart := pos
		for pos < n && src[pos] != '=' && src[pos] != '\n' && src[pos] != '\r' {
			pos++
		}
		if pos >= n || src[pos] != '=' {
			return nil, fmt.Errorf("%w: line %d: expected KEY=VALUE", types.ErrInvalidConfig, entryLine)
		}
		key := strings.TrimRight(src[keyStart:pos], " \t")
		if err := validateEnvKey(key); err != nil {
			return nil, fmt.Errorf("line %d: %w", entryLine, err)
		}

		// Consume '=' and skip horizontal whitespace before value.
		pos++
		for pos < n && (src[pos] == ' ' || src[pos] == '\t') {
			pos++
		}

		var val string
		if pos < n && src[pos] == '\'' {
			// Single-quoted literal value.
			pos++
			var sb strings.Builder
			closed := false
			for pos < n {
				ch := src[pos]
				if ch == '\'' {
					pos++
					closed = true
					break
				}
				if ch == '\x00' {
					return nil, fmt.Errorf("%w: line %d: value for %q must not contain NUL bytes", types.ErrInvalidConfig, entryLine, key)
				}
				if ch == '\r' && pos+1 < n && src[pos+1] == '\n' {
					sb.WriteByte('\n')
					pos += 2
					line++
					continue
				}
				if ch == '\n' {
					line++
				}
				sb.WriteByte(ch)
				pos++
			}
			if !closed {
				return nil, fmt.Errorf("%w: line %d: unterminated single-quoted value for %q", types.ErrInvalidConfig, entryLine, key)
			}
			val = sb.String()
			pos, err = consumeTrailingQuoted(src, pos, entryLine, key)
			if err != nil {
				return nil, err
			}
		} else if pos < n && src[pos] == '"' {
			// Double-quoted value with escape processing.
			pos++
			var sb strings.Builder
			closed := false
			for pos < n {
				ch := src[pos]
				if ch == '"' {
					pos++
					closed = true
					break
				}
				if ch == '\x00' {
					return nil, fmt.Errorf("%w: line %d: value for %q must not contain NUL bytes", types.ErrInvalidConfig, entryLine, key)
				}
				if ch == '\\' {
					pos++
					if pos >= n {
						return nil, fmt.Errorf("%w: line %d: unterminated double-quoted value for %q", types.ErrInvalidConfig, entryLine, key)
					}
					esc := src[pos]
					switch esc {
					case 'n':
						sb.WriteByte('\n')
					case 'r':
						sb.WriteByte('\r')
					case 't':
						sb.WriteByte('\t')
					case '"':
						sb.WriteByte('"')
					case '\\':
						sb.WriteByte('\\')
					case '\x00':
						return nil, fmt.Errorf("%w: line %d: value for %q must not contain NUL bytes", types.ErrInvalidConfig, entryLine, key)
					default:
						sb.WriteByte('\\')
						sb.WriteByte(esc)
						if esc == '\n' {
							line++
						}
					}
					pos++
					continue
				}
				if ch == '\r' && pos+1 < n && src[pos+1] == '\n' {
					sb.WriteByte('\n')
					pos += 2
					line++
					continue
				}
				if ch == '\n' {
					line++
				}
				sb.WriteByte(ch)
				pos++
			}
			if !closed {
				return nil, fmt.Errorf("%w: line %d: unterminated double-quoted value for %q", types.ErrInvalidConfig, entryLine, key)
			}
			val = sb.String()
			pos, err = consumeTrailingQuoted(src, pos, entryLine, key)
			if err != nil {
				return nil, err
			}
		} else {
			// Unquoted value until EOL or inline comment outside quotes.
			valStart := pos
			valEnd := pos
			for pos < n && src[pos] != '\n' && src[pos] != '\r' {
				if src[pos] == '\x00' {
					return nil, fmt.Errorf("%w: line %d: value for %q must not contain NUL bytes", types.ErrInvalidConfig, entryLine, key)
				}
				if src[pos] == '#' && (pos == valStart || src[pos-1] == ' ' || src[pos-1] == '\t') {
					pos = skipToEOL(src, pos)
					break
				}
				pos++
				valEnd = pos
			}
			val = strings.TrimRight(src[valStart:valEnd], " \t")
		}

		vars[key] = val
		pos, line = consumeLineEnding(src, pos, line)
	}

	return vars, nil
}

// EncodeUserEnvScript renders vars into deterministic, POSIX-shell-safe
// `export KEY='escaped'` lines sorted by key. Reserved MODALBOX_* or invalid
// keys are skipped defensively. Returns "" when vars has no valid entries.
func EncodeUserEnvScript(vars map[string]string) string {
	if len(vars) == 0 {
		return ""
	}
	keys := make([]string, 0, len(vars))
	for k := range vars {
		if validateEnvKey(k) != nil {
			continue
		}
		if strings.ContainsRune(vars[k], '\x00') {
			continue
		}
		keys = append(keys, k)
	}
	if len(keys) == 0 {
		return ""
	}
	sort.Strings(keys)

	var sb strings.Builder
	for _, k := range keys {
		sb.WriteString("export ")
		sb.WriteString(k)
		sb.WriteString("='")
		sb.WriteString(strings.ReplaceAll(vars[k], "'", `'\''`))
		sb.WriteString("'\n")
	}
	return sb.String()
}

func validateEnvKey(key string) error {
	if !envKeyRegexp.MatchString(key) {
		return fmt.Errorf("%w: invalid env variable name %q (must match ^[A-Za-z_][A-Za-z0-9_]*$)", types.ErrInvalidConfig, key)
	}
	if strings.HasPrefix(key, reservedEnvPrefix) {
		return fmt.Errorf("%w: env variable %q uses reserved %s prefix", types.ErrInvalidConfig, key, reservedEnvPrefix)
	}
	return nil
}

func validateEnvVars(vars map[string]string) (map[string]string, error) {
	if len(vars) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(vars))
	keys := make([]string, 0, len(vars))
	for k := range vars {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if err := validateEnvKey(k); err != nil {
			return nil, err
		}
		v := vars[k]
		if strings.ContainsRune(v, '\x00') {
			return nil, fmt.Errorf("%w: env variable %q value must not contain NUL bytes", types.ErrInvalidConfig, k)
		}
		out[k] = v
	}
	return out, nil
}

func consumeTrailingQuoted(src string, pos, entryLine int, key string) (int, error) {
	n := len(src)
	for pos < n && (src[pos] == ' ' || src[pos] == '\t') {
		pos++
	}
	if pos >= n || src[pos] == '\n' || src[pos] == '\r' {
		return pos, nil
	}
	if src[pos] == '#' {
		return skipToEOL(src, pos), nil
	}
	return pos, fmt.Errorf("%w: line %d: unexpected trailing characters after quoted value for %q", types.ErrInvalidConfig, entryLine, key)
}

func skipToEOL(src string, pos int) int {
	n := len(src)
	for pos < n && src[pos] != '\n' && src[pos] != '\r' {
		pos++
	}
	return pos
}

func consumeLineEnding(src string, pos, line int) (int, int) {
	n := len(src)
	if pos >= n {
		return pos, line
	}
	if src[pos] == '\r' {
		pos++
		if pos < n && src[pos] == '\n' {
			pos++
		}
		return pos, line + 1
	}
	if src[pos] == '\n' {
		return pos + 1, line + 1
	}
	return pos, line
}
