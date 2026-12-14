package console

import (
	"bytes"
	"strings"
	"unicode/utf8"
)

// PostgreSQL parses the whole gexec payload before executing any statements,
// with standard_conforming_strings enabled by the receiver. This scanner
// recognizes comments and quoted text only to locate transaction statements.
// The PostgreSQL parser remains responsible for SQL syntax.
func validateRestoreSQL(sql []byte) error {
	return validateSQLInput(sql, false)
}

func validateCloneSQL(sql []byte) error {
	return validateSQLInput(sql, true)
}

func validateSQLInput(sql []byte, clone bool) error {
	if !utf8.Valid(sql) || bytes.IndexByte(sql, 0) >= 0 {
		return fail("INPUT", "SQL input must be UTF-8 without NUL bytes.")
	}
	atStart, hasStatement := true, false
	var words []string
	for i := 0; i < len(sql); {
		switch raw := sql[i:]; {
		case strings.IndexByte(" \t\n\r\v\f", raw[0]) >= 0:
			i++
			continue
		case bytes.HasPrefix(raw, []byte("--")):
			end := bytes.IndexAny(raw, "\r\n")
			if end < 0 {
				i = len(sql)
			} else {
				i += end
			}
			continue
		case bytes.HasPrefix(raw, []byte("/*")):
			end := sqlCommentEnd(raw)
			if end == 0 {
				return fail("INPUT", "SQL input contains an unterminated block comment.")
			}
			i += end
			continue
		case raw[0] == ';':
			atStart = true
			words = words[:0]
			i++
			continue
		case raw[0] == '\\':
			return fail("INPUT", "SQL input cannot contain psql commands outside quoted text or comments.")
		}

		raw := sql[i:]
		switch {
		case sqlIdentStart(raw[0]):
			end := 1
			for end < len(raw) && (sqlIdentPart(raw[end]) || raw[end] == '$') {
				end++
			}
			word := strings.ToUpper(string(raw[:end]))
			if clone {
				if word == "PG_TERMINATE_BACKEND" || word == "PG_CANCEL_BACKEND" {
					return fail("INPUT", "Clone SQL cannot terminate or cancel other sessions.")
				}
				if len(words) < 3 {
					words = append(words, word)
					if cloneTouchesCluster(words) {
						return fail("INPUT", "Clone SQL cannot change database, role or tablespace definitions.")
					}
				}
			}
			if atStart {
				switch word {
				case "BEGIN", "START", "END", "COMMIT", "ROLLBACK", "ABORT", "PREPARE":
					return fail("INPUT", "SQL input cannot manage transactions. The CLI runs the file in one transaction.")
				}
			}
			i += end
			if word == "E" && i < len(sql) && sql[i] == '\'' {
				size := sqlQuoteEnd(sql[i:], true)
				if size == 0 {
					return fail("INPUT", "SQL input contains an unterminated escape string.")
				}
				i += size
			}
		case raw[0] == '\'' || raw[0] == '"':
			end := sqlQuoteEnd(raw, false)
			if end == 0 {
				return fail("INPUT", "SQL input contains unterminated quoted text.")
			}
			if clone && raw[0] == '"' {
				identifier := string(raw[1 : end-1])
				if strings.EqualFold(identifier, "pg_terminate_backend") || strings.EqualFold(identifier, "pg_cancel_backend") {
					return fail("INPUT", "Clone SQL cannot terminate or cancel other sessions.")
				}
			}
			i += end
		case raw[0] == '$':
			tag := sqlDollarTag(raw)
			if len(tag) == 0 {
				i++
				break
			}
			end := bytes.Index(raw[len(tag):], tag)
			if end < 0 {
				return fail("INPUT", "SQL input contains an unterminated dollar-quoted string.")
			}
			i += len(tag)*2 + end
		default:
			i++
		}
		atStart, hasStatement = false, true
	}
	if !hasStatement {
		return fail("INPUT", "SQL file contains no statement.")
	}
	return nil
}

func sqlIdentStart(b byte) bool {
	return b == '_' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= 0x80
}

func sqlIdentPart(b byte) bool {
	return sqlIdentStart(b) || b >= '0' && b <= '9'
}

func sqlDollarTag(raw []byte) []byte {
	i := 1
	if i < len(raw) && sqlIdentStart(raw[i]) {
		for i < len(raw) && sqlIdentPart(raw[i]) {
			i++
		}
	}
	if i < len(raw) && raw[i] == '$' {
		return raw[:i+1]
	}
	return nil
}

func sqlQuoteEnd(raw []byte, escapes bool) int {
	quote := raw[0]
	for i := 1; i < len(raw); i++ {
		if raw[i] == '\\' && escapes {
			i++
		} else if raw[i] == quote {
			if i+1 == len(raw) || raw[i+1] != quote {
				return i + 1
			}
			i++
		}
	}
	return 0
}

func sqlCommentEnd(raw []byte) int {
	depth := 1
	for i := 2; i+1 < len(raw); i++ {
		switch {
		case raw[i] == '/' && raw[i+1] == '*':
			depth++
			i++
		case raw[i] == '*' && raw[i+1] == '/':
			depth--
			i++
			if depth == 0 {
				return i + 1
			}
		}
	}
	return 0
}

func cloneTouchesCluster(words []string) bool {
	if len(words) == 2 {
		switch words[0] {
		case "CREATE", "DROP", "ALTER":
			switch words[1] {
			case "DATABASE", "ROLE", "USER", "TABLESPACE", "SYSTEM", "GROUP":
				return true
			}
		}
	}
	return len(words) == 3 && words[0] == "COMMENT" && words[1] == "ON" && words[2] == "DATABASE"
}
