// Package text holds the user-facing Ukrainian texts from
// resources/i18n/uk.tsv and the small text helpers the reports share.
package text

import (
	"bufio"
	"bytes"
	"fmt"
	"strings"

	"github.com/sl4wa/loe-schedule-go-api/resources"
)

var messages = mustLoad()

func mustLoad() map[string]string {
	data, err := resources.FS.ReadFile("i18n/uk.tsv")
	if err != nil {
		panic(err)
	}
	m, err := parse(data)
	if err != nil {
		panic(err)
	}
	return m
}

// parse reads "key<TAB>value" lines; values use the TSV escapes.
func parse(data []byte) (map[string]string, error) {
	m := make(map[string]string)
	sc := bufio.NewScanner(bytes.NewReader(data))
	for n := 1; sc.Scan(); n++ {
		line := sc.Text()
		if strings.TrimSpace(line) == "" {
			continue
		}
		key, value, ok := strings.Cut(line, "\t")
		if !ok {
			return nil, fmt.Errorf("uk.tsv line %d: expected key<TAB>value", n)
		}
		m[key] = UnescapeTSV(value)
	}
	return m, sc.Err()
}

// Message renders the text for key with {1}..{9} replaced by args. An unknown
// key or a wrong number of arguments is a programming error and panics.
func Message(key string, args ...string) string {
	value, ok := messages[key]
	if !ok {
		panic("text: unknown message " + key)
	}
	var b strings.Builder
	used := 0
	for i := 0; i < len(value); i++ {
		if i+2 < len(value) && value[i] == '{' && value[i+1] >= '1' &&
			value[i+1] <= '9' && value[i+2] == '}' {
			n := int(value[i+1] - '1')
			if n >= len(args) {
				panic(fmt.Sprintf("text: message %s needs argument {%d}", key, n+1))
			}
			b.WriteString(args[n])
			used = max(used, n+1)
			i += 2
			continue
		}
		b.WriteByte(value[i])
	}
	if used != len(args) {
		panic(fmt.Sprintf("text: message %s takes %d argument(s), got %d", key, used, len(args)))
	}
	return b.String()
}

// EscapeTSV escapes a TSV field: backslash, tab, newline and carriage
// return.
func EscapeTSV(s string) string {
	return tsvEscaper.Replace(s)
}

var tsvEscaper = strings.NewReplacer(`\`, `\\`, "\t", `\t`, "\n", `\n`, "\r", `\r`)

// UnescapeTSV undoes EscapeTSV. An unknown escape keeps the escaped byte and
// a trailing backslash is kept as is.
func UnescapeTSV(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' {
			b.WriteByte(s[i])
			continue
		}
		i++
		if i == len(s) {
			b.WriteByte('\\')
			break
		}
		switch s[i] {
		case 't':
			b.WriteByte('\t')
		case 'n':
			b.WriteByte('\n')
		case 'r':
			b.WriteByte('\r')
		default:
			b.WriteByte(s[i])
		}
	}
	return b.String()
}
