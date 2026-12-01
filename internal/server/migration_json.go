package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strconv"
	"strings"
)

// The V2 baseline re-encodes legacy project JSON after parsing it. JavaScript
// rounds numbers to binary64, keeps the last duplicate key and emits array-index
// keys first. Keeping raw JSON would write different historical event payloads.
func legacyJSONStringify(raw []byte) (string, error) {
	if !json.Valid(raw) {
		return "", errors.New("invalid JSON in project baseline")
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	return readLegacyJSON(d, raw)
}

func readLegacyJSON(d *json.Decoder, raw []byte) (string, error) {
	from := d.InputOffset()
	token, err := d.Token()
	if err != nil {
		return "", err
	}
	switch v := token.(type) {
	case nil:
		return "null", nil
	case bool:
		return strconv.FormatBool(v), nil
	case string:
		source := raw[from:d.InputOffset()]
		return canonicalJSONString(source[bytes.IndexByte(source, '"'):]), nil
	case json.Number:
		n, _ := v.Float64()
		if math.IsInf(n, 0) {
			return "null", nil
		}
		if n == 0 {
			return "0", nil
		}
		b, err := json.Marshal(n)
		return string(b), err
	case json.Delim:
		if v == '[' {
			var members []string
			for d.More() {
				entry, err := readLegacyJSON(d, raw)
				if err != nil {
					return "", err
				}
				members = append(members, entry)
			}
			_, err = d.Token()
			return "[" + strings.Join(members, ",") + "]", err
		}
		seen := map[string]string{}
		indices := map[string]uint64{}
		var keys []string
		for d.More() {
			key, err := readLegacyJSON(d, raw)
			if err != nil {
				return "", err
			}
			value, err := readLegacyJSON(d, raw)
			if err != nil {
				return "", err
			}
			if _, found := seen[key]; !found {
				keys = append(keys, key)
				digits := key[1 : len(key)-1]
				n, err := strconv.ParseUint(digits, 10, 32)
				if err == nil && n < math.MaxUint32 && strconv.FormatUint(n, 10) == digits {
					indices[key] = n
				}
			}
			seen[key] = value
		}
		slices.SortStableFunc(keys, func(a, b string) int {
			ai, an := indices[a]
			bi, bn := indices[b]
			switch {
			case an && !bn:
				return -1
			case !an && bn:
				return 1
			case ai < bi:
				return -1
			case ai > bi:
				return 1
			default:
				return 0
			}
		})
		for i, key := range keys {
			keys[i] = key + ":" + seen[key]
		}
		_, err = d.Token()
		return "{" + strings.Join(keys, ",") + "}", err
	}
	return "", errors.New("unknown JSON token")
}

func canonicalJSONString(raw []byte) string {
	var out strings.Builder
	out.WriteByte('"')
	for i := 1; i < len(raw)-1; i++ {
		if raw[i] != '\\' {
			out.WriteByte(raw[i])
			continue
		}
		i++
		switch raw[i] {
		case '/':
			out.WriteByte('/')
		case 'u':
			code, _ := strconv.ParseUint(string(raw[i+1:i+5]), 16, 16)
			i += 4
			if code >= 0xd800 && code <= 0xdbff && i+6 < len(raw)-1 && raw[i+1] == '\\' && raw[i+2] == 'u' {
				low, _ := strconv.ParseUint(string(raw[i+3:i+7]), 16, 16)
				if low >= 0xdc00 && low <= 0xdfff {
					out.WriteRune(rune(0x10000 + (code-0xd800)*1024 + low - 0xdc00))
					i += 6
					continue
				}
			}
			switch code {
			case 8:
				out.WriteString(`\b`)
			case 9:
				out.WriteString(`\t`)
			case 10:
				out.WriteString(`\n`)
			case 12:
				out.WriteString(`\f`)
			case 13:
				out.WriteString(`\r`)
			case 34:
				out.WriteString(`\"`)
			case 92:
				out.WriteString(`\\`)
			default:
				if code < 32 || code >= 0xd800 && code <= 0xdfff {
					out.WriteString(`\u` + strings.ToLower(string(raw[i-3:i+1])))
				} else {
					out.WriteRune(rune(code))
				}
			}
		default:
			out.WriteByte('\\')
			out.WriteByte(raw[i])
		}
	}
	out.WriteByte('"')
	return out.String()
}
