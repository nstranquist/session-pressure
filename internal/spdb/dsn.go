package spdb

import (
	"net/url"
	"strings"
)

// translatePragmaDSN converts modernc.org/sqlite _pragma=key(val) query
// parameters into mattn/go-sqlite3 _key=val parameters while preserving the
// file: URI prefix and all other query parameters (mode, immutable, _txlock,
// etc.).
func translatePragmaDSN(dsn string) string {
	idx := strings.IndexByte(dsn, '?')
	if idx < 0 {
		return dsn
	}
	base := dsn[:idx]
	rawQuery := dsn[idx+1:]
	params, err := url.ParseQuery(rawQuery)
	if err != nil {
		return dsn
	}
	pragmas, ok := params["_pragma"]
	if !ok {
		return dsn
	}
	params.Del("_pragma")
	for _, entry := range pragmas {
		key, val, parsed := parsePragmaParam(entry)
		if !parsed {
			continue
		}
		params.Set("_"+key, val)
	}
	if len(params) == 0 {
		return base
	}
	return base + "?" + params.Encode()
}

func parsePragmaParam(entry string) (key, val string, ok bool) {
	s := strings.TrimSpace(entry)
	if s == "" {
		return "", "", false
	}
	if open := strings.IndexByte(s, '('); open > 0 && strings.HasSuffix(s, ")") {
		key = strings.TrimSpace(s[:open])
		val = strings.TrimSpace(s[open+1 : len(s)-1])
	} else if eq := strings.IndexByte(s, '='); eq > 0 {
		key = strings.TrimSpace(s[:eq])
		val = strings.TrimSpace(s[eq+1:])
	} else {
		return "", "", false
	}
	key = strings.ToLower(key)
	val = strings.Trim(val, "'\"")
	if key == "" || val == "" {
		return "", "", false
	}
	return key, val, true
}
