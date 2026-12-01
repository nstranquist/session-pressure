package sessionpressurecmd

import (
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// maxHumanDuration caps parsed durations well below math.MaxInt64 (~292 years)
// so calendar arithmetic such as time.Now().Add(-d) cannot overflow.
const maxHumanDuration = 100 * 365 * 24 * time.Hour

var humanDurationUnits = map[string]uint64{
	"ns": uint64(time.Nanosecond),
	"us": uint64(time.Microsecond),
	"µs": uint64(time.Microsecond), // U+00B5 micro sign
	"μs": uint64(time.Microsecond), // U+03BC Greek letter mu
	"ms": uint64(time.Millisecond),
	"s":  uint64(time.Second),
	"m":  uint64(time.Minute),
	"h":  uint64(time.Hour),
	"d":  uint64(24 * time.Hour),
	"w":  uint64(7 * 24 * time.Hour),
}

// parseHumanDuration parses a Go duration string extended with day ("d" = 24h)
// and week ("w" = 7d = 168h) suffixes, including compound and fractional forms
// such as "7d", "30d", "1w", "1w2d12h", "1.5d", and standard Go durations like
// "24h" or "500ms". Parsed magnitudes are bounded by maxHumanDuration.
func parseHumanDuration(raw string) (time.Duration, error) {
	if raw == "" {
		return 0, fmt.Errorf("invalid duration %q", raw)
	}
	s := raw
	neg := false
	if s[0] == '-' || s[0] == '+' {
		neg = s[0] == '-'
		s = s[1:]
	}
	if s == "0" {
		return 0, nil
	}
	if s == "" {
		return 0, fmt.Errorf("invalid duration %q", raw)
	}

	const maxVal = uint64(maxHumanDuration)
	var total uint64

	for s != "" {
		var intPart, fracPart uint64
		var fracScale float64 = 1
		hasInt := false
		hasFrac := false

		if !(s[0] == '.' || ('0' <= s[0] && s[0] <= '9')) {
			return 0, fmt.Errorf("invalid duration %q", raw)
		}

		// Integer part.
		for s != "" && '0' <= s[0] && s[0] <= '9' {
			hasInt = true
			digit := uint64(s[0] - '0')
			if intPart > (maxVal-digit)/10 {
				return 0, fmt.Errorf("duration %q exceeds maximum %s", raw, maxHumanDuration)
			}
			intPart = intPart*10 + digit
			s = s[1:]
		}

		// Fractional part.
		if s != "" && s[0] == '.' {
			s = s[1:]
			overflow := false
			for s != "" && '0' <= s[0] && s[0] <= '9' {
				hasFrac = true
				if !overflow {
					digit := uint64(s[0] - '0')
					if fracPart > (1<<63-1)/10 {
						overflow = true
					} else {
						fracPart = fracPart*10 + digit
						fracScale *= 10
					}
				}
				s = s[1:]
			}
		}

		if !hasInt && !hasFrac {
			return 0, fmt.Errorf("invalid duration %q", raw)
		}

		// Unit suffix: scan until next digit or decimal point.
		unitEnd := 0
		for unitEnd < len(s) {
			c := s[unitEnd]
			if c == '.' || ('0' <= c && c <= '9') {
				break
			}
			_, size := utf8.DecodeRuneInString(s[unitEnd:])
			unitEnd += size
		}
		if unitEnd == 0 {
			return 0, fmt.Errorf("invalid duration %q: missing unit", raw)
		}
		unitStr := s[:unitEnd]
		s = s[unitEnd:]

		unit, ok := humanDurationUnits[unitStr]
		if !ok {
			if strings.ContainsAny(unitStr, " \t\r\n") {
				return 0, fmt.Errorf("invalid duration %q", raw)
			}
			return 0, fmt.Errorf("invalid duration %q: unknown unit %q", raw, unitStr)
		}

		if intPart > maxVal/unit {
			return 0, fmt.Errorf("duration %q exceeds maximum %s", raw, maxHumanDuration)
		}
		v := intPart * unit
		if hasFrac && fracPart > 0 {
			fracContribution := float64(fracPart) * (float64(unit) / fracScale)
			if fracContribution > float64(maxVal-v) {
				return 0, fmt.Errorf("duration %q exceeds maximum %s", raw, maxHumanDuration)
			}
			v += uint64(fracContribution)
		}
		if v > maxVal-total {
			return 0, fmt.Errorf("duration %q exceeds maximum %s", raw, maxHumanDuration)
		}
		total += v
	}

	if neg {
		return -time.Duration(total), nil
	}
	return time.Duration(total), nil
}
