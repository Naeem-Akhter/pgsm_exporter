package indexadvisor

import (
	"regexp"
	"slices"
	"strings"
)

// condition is one part of a scan's filter that a btree index on column
// could answer.
type condition struct {
	column string
	// equality is true for =, = ANY and IS NULL, which can all come first
	// in an index; false for a range.
	equality bool
}

// identifier matches a column name as EXPLAIN prints it.
const identifier = `("(?:[^"]|"")+"|[a-z_\x80-\xff][a-z0-9_$\x80-\xff]*)`

// leftColumn matches "alias.column <op> rest", where the column may be
// cast to text, which EXPLAIN prints for varchar columns: an index on the
// varchar column answers that comparison too.
var leftColumn = regexp.MustCompile(`^(?:\(` + identifier + `\.` + identifier + `\)::text|` +
	identifier + `\.` + identifier + `) (= ANY|=|<=|>=|<|>|IS NULL)(?: (.+))?$`)

// rightColumn matches "constant <op> alias.column".
var rightColumn = regexp.MustCompile(`^(\S+) (=|<=|>=|<|>) ` + identifier + `\.` + identifier + `$`)

// conditions returns the parts of filter, a Filter line of EXPLAIN
// (VERBOSE), that an index on alias's columns could answer. The parts of
// a top-level AND are judged one by one; a part that is an OR, a function
// of the column, <>, LIKE or a comparison with another column of the
// table is left out, because a plain btree index does not help it.
func conditions(filter, alias string) []condition {
	var out []condition
	for _, part := range splitAnd(filter) {
		c, ok := parseCondition(part, alias)
		if !ok || slices.ContainsFunc(out, func(o condition) bool { return o.column == c.column && (o.equality || !c.equality) }) {
			continue
		}
		// An equality on a column replaces a range on it.
		out = slices.DeleteFunc(out, func(o condition) bool { return o.column == c.column })
		out = append(out, c)
	}
	return out
}

func parseCondition(part, alias string) (condition, bool) {
	var table, column, op, rest string
	if m := leftColumn.FindStringSubmatch(part); m != nil {
		table, column, op, rest = m[1]+m[3], m[2]+m[4], m[5], m[6]
		if (op == "IS NULL") != (rest == "") {
			return condition{}, false
		}
	} else if m := rightColumn.FindStringSubmatch(part); m != nil {
		rest, op, table, column = m[1], m[2], m[3], m[4]
	} else {
		return condition{}, false
	}
	// The other side must not depend on the row: no column of this table,
	// and no AND or OR that the split left in.
	if unquote(table) != alias || mentions(rest, table) || strings.Contains(rest, " OR ") {
		return condition{}, false
	}
	return condition{column: unquote(column), equality: op == "=" || op == "= ANY" || op == "IS NULL"}, true
}

// mentions reports whether expr refers to a column of table.
func mentions(expr, table string) bool {
	for rest := expr; ; {
		i := strings.Index(rest, table+".")
		if i < 0 {
			return false
		}
		if i == 0 || !isWord(rest[i-1]) {
			return true
		}
		rest = rest[i+1:]
	}
}

func isWord(b byte) bool {
	return b == '_' || b == '$' || b == '"' || b >= 0x80 ||
		'a' <= b && b <= 'z' || 'A' <= b && b <= 'Z' || '0' <= b && b <= '9'
}

// splitAnd splits "((a) AND (b))" into "a" and "b", without the
// parentheses around each. Quoted strings and names are skipped over.
func splitAnd(s string) []string {
	s = trimParens(s)
	var parts []string
	start := 0
	for i, depth := 0, 0; i < len(s); i++ {
		switch s[i] {
		case '\'', '"':
			i = skipQuoted(s, i)
		case '(', '[':
			depth++
		case ')', ']':
			depth--
		case ' ':
			if depth == 0 && strings.HasPrefix(s[i:], " AND ") {
				parts = append(parts, splitAnd(s[start:i])...)
				start = i + len(" AND ")
				i = start - 1
			}
		}
	}
	if start == 0 {
		return []string{s}
	}
	return append(parts, splitAnd(s[start:])...)
}

// trimParens removes parentheses that enclose all of s.
func trimParens(s string) string {
	for strings.HasPrefix(s, "(") {
		depth, end := 0, -1
		for i := 0; i < len(s) && end < 0; i++ {
			switch s[i] {
			case '\'', '"':
				i = skipQuoted(s, i)
			case '(':
				depth++
			case ')':
				if depth--; depth == 0 {
					end = i
				}
			}
		}
		if end != len(s)-1 {
			return s
		}
		s = s[1:end]
	}
	return s
}

// skipQuoted returns the index of the quote that closes the one at i. A
// doubled quote inside reads as one string closing and the next opening,
// which skips the same text.
func skipQuoted(s string, i int) int {
	if j := strings.IndexByte(s[i+1:], s[i]); j >= 0 {
		return i + 1 + j
	}
	return len(s) - 1
}

// unquote turns an identifier as printed into its name.
func unquote(id string) string {
	if strings.HasPrefix(id, `"`) {
		return strings.ReplaceAll(id[1:len(id)-1], `""`, `"`)
	}
	return id
}
