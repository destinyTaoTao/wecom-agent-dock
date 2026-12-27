package agent

import "strings"

// Conservative MySQL subset for Toolbox. The server's read-only account is
// still required: SQL dialects, stored functions and views are server policy.
func readQuery(query string) bool {
	ok, _ := checkReadQuery(query)
	return ok
}

func checkReadQuery(query string) (bool, string) {
	q := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(query), ";"))
	var tokens []string
	for i := 0; i < len(q); {
		c := q[i]
		switch {
		case strings.ContainsRune(" \t\r\n", rune(c)):
			i++
			continue
		case c == '\'' || c == '"' || c == 96:
			i++
			for {
				if i == len(q) || q[i] == 0 {
					return false, "unterminated SQL string or identifier"
				}
				if q[i] == '\\' {
					// Permit LIKE wildcard escapes \_ and \% inside single-quoted literals only.
					if c == '\'' && i+1 < len(q) && (q[i+1] == '_' || q[i+1] == '%') {
						i += 2
						continue
					}
					return false, "backslash escapes are not allowed in SQL literals"
				}
				i++
				if q[i-1] == c {
					if i == len(q) || q[i] != c {
						break
					}
					i++
				}
			}
			tokens = append(tokens, "<quoted>")
		case wordByte(c):
			j := i + 1
			for j < len(q) && wordByte(q[j]) {
				j++
			}
			tokens = append(tokens, strings.ToUpper(q[i:j]))
			i = j
		case strings.ContainsRune("(),.=<>!+-*/%&|^~", rune(c)):
			if strings.HasPrefix(q[i:], "/*") || strings.HasPrefix(q[i:], "--") {
				return false, "SQL comments (-- or /* */) are not allowed; retry without comments"
			}
			tokens = append(tokens, q[i:i+1])
			i++
		case c == '#':
			return false, "SQL comments (#) are not allowed; retry without comments"
		case c == ';':
			return false, "only a single SQL statement is allowed"
		default:
			return false, "unsupported SQL token or syntax"
		}
	}
	if len(tokens) < 2 {
		return false, "SQL statement is empty or too short"
	}
	switch tokens[0] {
	case "SELECT", "WITH", "EXPLAIN", "DESCRIBE", "DESC", "SHOW":
	default:
		return false, "only read-only SELECT/WITH/EXPLAIN/DESC/SHOW queries are allowed"
	}
	selectSeen := false
	for i, t := range tokens {
		switch t {
		case "SELECT":
			selectSeen = true
		case "INSERT", "DELETE", "UPDATE", "REPLACE", "DROP", "CREATE", "ALTER", "TRUNCATE", "RENAME", "CALL", "DO", "SET", "LOAD", "LOCK", "UNLOCK", "HANDLER", "OUTFILE", "DUMPFILE", "INTO", "PROCEDURE", "GRANT", "REVOKE", "EXECUTE", "PREPARE", "ANALYZE", "FLUSH", "INSTALL", "UNINSTALL", "KILL", "FOR", "RETURNING":
			isShowCreate := t == "CREATE" && i == 1 && tokens[0] == "SHOW" && len(tokens) > 2 && (tokens[2] == "TABLE" || tokens[2] == "VIEW")
			isReplaceFn := t == "REPLACE" && i+1 < len(tokens) && tokens[i+1] == "(" && selectSeen
			isSubstringFor := t == "FOR" && i >= 2 && tokens[i-2] == "FROM" && i+1 < len(tokens) && isDigits(tokens[i+1])
			if !isShowCreate && !isReplaceFn && !isSubstringFor {
				return false, "disallowed SQL keyword: " + t
			}
		}
		if t != "(" || i == 0 {
			continue
		}
		prev := tokens[i-1]
		if prev == "<quoted>" || i >= 2 && tokens[i-2] == "." {
			return false, "qualified or quoted SQL function calls are not allowed"
		}
		if !wordByte(prev[0]) {
			continue
		}
		switch prev {
		case "IN", "NOT", "EXISTS", "AS", "AND", "OR", "ON", "WHERE", "FROM", "JOIN", "USING", "INDEX", "BY", "HAVING", "OVER", "PARTITION", "CASE", "WHEN", "THEN", "ELSE", "LIKE", "BETWEEN", "IS", "REGEXP", "RLIKE", "SELECT", "DISTINCT", "UNION", "INTERSECT", "EXCEPT", "ALL",
			"COUNT", "SUM", "MIN", "MAX", "AVG", "GROUP_CONCAT", "ANY_VALUE", "ROW_NUMBER", "RANK", "DENSE_RANK", "LAG", "LEAD", "FIRST_VALUE", "LAST_VALUE", "NTH_VALUE", "NTILE",
			"DATE", "DATE_FORMAT", "DATE_ADD", "DATE_SUB", "DATEDIFF", "TIMEDIFF", "TIMESTAMPDIFF", "TIMESTAMPADD", "TIMESTAMP", "TIME_FORMAT", "TO_DAYS", "FROM_DAYS", "STR_TO_DATE", "FROM_UNIXTIME", "UNIX_TIMESTAMP", "NOW", "CURDATE", "CURRENT_DATE", "CURRENT_TIMESTAMP", "UTC_TIMESTAMP", "UTC_DATE", "SYSDATE", "CONVERT_TZ", "YEAR", "MONTH", "DAY", "HOUR", "MINUTE", "SECOND", "TIME", "WEEK", "LAST_DAY", "EXTRACT", "DAYOFWEEK", "DAYOFMONTH", "DAYOFYEAR", "WEEKDAY", "WEEKOFYEAR", "QUARTER", "SEC_TO_TIME", "TIME_TO_SEC",
			"IF", "IFNULL", "ISNULL", "NULLIF", "COALESCE", "GREATEST", "LEAST", "ELT", "FIELD", "ROUND", "ABS", "FLOOR", "CEIL", "CEILING", "MOD", "SIGN", "POW", "POWER", "SQRT", "BIT_COUNT", "CAST", "CONVERT", "DECIMAL", "CHAR", "NCHAR", "VARCHAR", "NVARCHAR", "BINARY", "VARBINARY", "DATETIME", "SIGNED", "UNSIGNED", "INT", "INTEGER", "BIGINT", "DOUBLE", "FLOAT",
			"CONCAT", "CONCAT_WS", "SUBSTRING", "SUBSTR", "SUBSTRING_INDEX", "MID", "LEFT", "RIGHT", "LPAD", "RPAD", "LOWER", "LCASE", "UPPER", "UCASE", "TRIM", "LTRIM", "RTRIM", "REVERSE", "FORMAT", "REPLACE", "LENGTH", "CHAR_LENGTH", "CHARACTER_LENGTH", "OCTET_LENGTH", "LOCATE", "INSTR", "POSITION", "FIND_IN_SET", "STRCMP", "HEX", "UNHEX", "MD5", "SHA1", "SHA2", "CRC32",
			"REGEXP_LIKE", "REGEXP_SUBSTR", "REGEXP_INSTR",
			"INET_NTOA", "INET_ATON", "INET6_NTOA", "INET6_ATON",
			"JSON_EXTRACT", "JSON_UNQUOTE", "JSON_VALUE", "JSON_SEARCH", "JSON_TYPE", "JSON_LENGTH", "JSON_CONTAINS", "JSON_CONTAINS_PATH", "JSON_DEPTH", "JSON_OBJECT", "JSON_ARRAY", "JSON_ARRAYAGG", "JSON_OBJECTAGG", "JSON_VALID", "JSON_KEYS", "JSON_PRETTY", "DATABASE", "VERSION":
		default:
			return false, "unsupported SQL function: " + prev
		}
	}
	if tokens[0] == "WITH" && !selectSeen {
		return false, "WITH query must contain SELECT"
	}
	return true, ""
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func wordByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '$'
}

// Custom providers may expose SQL under other, explicitly allowlisted names.
// Never treat a renamed SQL argument as an opaque free-form query.
func checkSQLArguments(tool string, args map[string]any) (bool, string) {
	isSQL := tool == "sql" || strings.HasSuffix(tool, "-sql") || strings.HasSuffix(tool, "-sql-query") || tool == "sql-query"
	seen := false
	for key, value := range args {
		k := strings.ToLower(strings.ReplaceAll(key, "_", ""))
		if k == "sql" || k == "sqlstatement" || k == "sqlquery" || isSQL && (k == "query" || k == "statement") {
			if seen {
				return false, "ambiguous SQL arguments"
			}
			seen = true
			q, _ := value.(string)
			if ok, why := checkReadQuery(q); !ok {
				return false, why
			}
		}
	}
	if isSQL && !seen {
		return false, "missing SQL query"
	}
	return true, ""
}
