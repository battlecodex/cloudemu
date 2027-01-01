package tablestorage

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	driver "github.com/stackshy/cloudemu/v2/services/tablestorage/driver"
)

const (
	odataTypeSuffix = "@odata.type"
	edmDouble       = "Edm.Double"
)

// tableNameFromDelete extracts "name" from a "Tables('name')" path.
func tableNameFromDelete(path string) string {
	open := strings.IndexByte(path, '(')
	closeIdx := strings.LastIndexByte(path, ')')

	if open < 0 || closeIdx < 0 || closeIdx <= open {
		return ""
	}

	inner := path[open+1 : closeIdx]

	return strings.Trim(inner, "'")
}

// splitEntityPath splits "table(predicate)" into ("table", "predicate", true).
// A bare "table" with no parentheses returns ok=false.
func splitEntityPath(path string) (table, predicate string, ok bool) {
	open := strings.IndexByte(path, '(')
	if open < 0 {
		return "", "", false
	}

	closeIdx := strings.LastIndexByte(path, ')')
	if closeIdx < 0 || closeIdx <= open {
		return "", "", false
	}

	return path[:open], path[open+1 : closeIdx], true
}

// parseKeyPredicate parses "PartitionKey='p',RowKey='r'" into ("p", "r"). The
// two clauses may appear in either order, but a single-entity key predicate
// must name BOTH keys: a malformed clause, an unknown key, or a missing key
// makes it invalid (ok=false → 400 InvalidInput) rather than a partial key that
// then reports the entity as not-found (404).
func parseKeyPredicate(predicate string) (partitionKey, rowKey string, ok bool) {
	var havePK, haveRK bool

	for _, clause := range splitTopLevel(predicate) {
		key, val, found := strings.Cut(clause, "=")
		if !found {
			return "", "", false
		}

		key = strings.TrimSpace(key)
		val = unquote(strings.TrimSpace(val))

		switch key {
		case "PartitionKey":
			partitionKey, havePK = val, true
		case "RowKey":
			rowKey, haveRK = val, true
		default:
			return "", "", false
		}
	}

	if !havePK || !haveRK {
		return "", "", false
	}

	return partitionKey, rowKey, true
}

// splitTopLevel splits on commas that are not inside single-quoted strings, so
// a key value containing a comma survives.
func splitTopLevel(s string) []string {
	var (
		parts   []string
		start   int
		inQuote bool
	)

	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\'':
			inQuote = !inQuote
		case ',':
			if !inQuote {
				parts = append(parts, s[start:i])
				start = i + 1
			}
		}
	}

	parts = append(parts, s[start:])

	return parts
}

// unquote strips surrounding single quotes and unescapes doubled quotes, which
// is how OData escapes a literal apostrophe.
func unquote(s string) string {
	if len(s) >= 2 && s[0] == '\'' && s[len(s)-1] == '\'' {
		s = s[1 : len(s)-1]
	}

	return strings.ReplaceAll(s, "''", "'")
}

// entityToJSON copies an entity's properties into a fresh JSON map. The
// PartitionKey/RowKey and user properties round-trip verbatim, except an
// Edm.Int64 (stored as a native int64) is rendered as a JSON string and an
// Edm.Double (stored as float64) is rendered with a decimal point or exponent
// even when its value is a whole number (e.g. 1.0), matching Azure Table wire
// format.
func entityToJSON(e driver.Entity) map[string]any {
	out := make(map[string]any, len(e)+1)
	for k, v := range e {
		switch n := v.(type) {
		case int64:
			out[k] = strconv.FormatInt(n, 10)
		case float64:
			out[k] = formatDouble(n)
		case json.Number:
			if e[k+odataTypeSuffix] == edmDouble {
				if f, err := n.Float64(); err == nil {
					out[k] = formatDouble(f)
					continue
				}
			}

			out[k] = n
		default:
			out[k] = v
		}
	}

	return out
}

// formatDouble renders v as a JSON number containing a decimal point or
// exponent so clients and Azure Table parsers recognize whole Doubles (e.g. 1.0)
// as Edm.Double rather than Edm.Int32.
func formatDouble(v float64) any {
	b, err := json.Marshal(v)
	if err != nil {
		return v
	}

	s := string(b)
	if !strings.ContainsAny(s, ".eE") {
		s += ".0"
	}

	return json.Number(s)
}

// decodeEntityJSON unmarshals a JSON entity while preserving numeric literal
// formatting via json.Number so 1.0 (Edm.Double) stays distinct from 1
// (Edm.Int32).
func decodeEntityJSON(data []byte) (driver.Entity, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()

	var ent driver.Entity
	if err := dec.Decode(&ent); err != nil {
		return nil, err
	}

	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("unexpected trailing data in entity JSON")
	}

	return ent, nil
}

// atoiDefault parses s as an int, returning def when s is empty or invalid.
func atoiDefault(s string, def int) int {
	if s == "" {
		return def
	}

	if n, err := strconv.Atoi(s); err == nil {
		return n
	}

	return def
}

func scheme(r *http.Request) string {
	if r.TLS != nil {
		return "https"
	}

	return "http"
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}

func decodeJSON(w http.ResponseWriter, r *http.Request, v any) error {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		return err
	}

	return json.Unmarshal(data, v)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", contentTypeJSON+";odata=minimalmetadata;streaming=true;charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
