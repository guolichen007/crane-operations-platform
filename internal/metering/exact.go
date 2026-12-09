package metering

import (
	"errors"
	"fmt"
	"math/big"
	"strings"
)

const (
	exactScaleDigits = 6
	exactScaleFactor = 1_000_000
)

var (
	ErrExactNumber = errors.New("invalid exact non-negative decimal")
	bigScale       = big.NewInt(exactScaleFactor)
)

// ExactDecimal represents an exact non-negative fixed-scale (10^-6) decimal using big.Int,
// completely avoiding float64 roundtrip precision loss, NaN, Infinity, or silent rounding.
type ExactDecimal struct {
	scaled *big.Int
}

func ZeroExact() ExactDecimal { return ExactDecimal{scaled: big.NewInt(0)} }

// ParseExactNonNegative parses a canonical non-negative decimal string (up to 6 decimal places,
// no exponent, no sign, no whitespace) into ExactDecimal.
func ParseExactNonNegative(s string) (ExactDecimal, error) {
	if s == "" {
		return ExactDecimal{}, fmt.Errorf("%w: empty", ErrExactNumber)
	}
	if strings.ContainsAny(s, " \t\r\n+-eE") {
		return ExactDecimal{}, fmt.Errorf("%w: non-canonical format %q", ErrExactNumber, s)
	}
	parts := strings.Split(s, ".")
	if len(parts) > 2 {
		return ExactDecimal{}, fmt.Errorf("%w: multiple decimal points %q", ErrExactNumber, s)
	}
	intPart := parts[0]
	if intPart == "" || len(intPart) > 24 {
		return ExactDecimal{}, fmt.Errorf("%w: integer part length %q", ErrExactNumber, s)
	}
	for i := 0; i < len(intPart); i++ {
		if intPart[i] < '0' || intPart[i] > '9' {
			return ExactDecimal{}, fmt.Errorf("%w: non-digit in %q", ErrExactNumber, s)
		}
	}
	fracPart := ""
	if len(parts) == 2 {
		fracPart = parts[1]
		if fracPart == "" || len(fracPart) > exactScaleDigits {
			return ExactDecimal{}, fmt.Errorf("%w: fraction digits must be 1..%d in %q", ErrExactNumber, exactScaleDigits, s)
		}
		for i := 0; i < len(fracPart); i++ {
			if fracPart[i] < '0' || fracPart[i] > '9' {
				return ExactDecimal{}, fmt.Errorf("%w: non-digit fraction in %q", ErrExactNumber, s)
			}
		}
	}
	paddedFrac := fracPart + strings.Repeat("0", exactScaleDigits-len(fracPart))
	intVal, ok := new(big.Int).SetString(intPart, 10)
	if !ok {
		return ExactDecimal{}, fmt.Errorf("%w: %q", ErrExactNumber, s)
	}
	fracVal, ok := new(big.Int).SetString(paddedFrac, 10)
	if !ok {
		return ExactDecimal{}, fmt.Errorf("%w: %q", ErrExactNumber, s)
	}
	total := new(big.Int).Mul(intVal, bigScale)
	total.Add(total, fracVal)
	return ExactDecimal{scaled: total}, nil
}

func (d ExactDecimal) Cmp(o ExactDecimal) int {
	a := d.scaled
	if a == nil {
		a = big.NewInt(0)
	}
	b := o.scaled
	if b == nil {
		b = big.NewInt(0)
	}
	return a.Cmp(b)
}

func (d ExactDecimal) Add(o ExactDecimal) ExactDecimal {
	a := d.scaled
	if a == nil {
		a = big.NewInt(0)
	}
	b := o.scaled
	if b == nil {
		b = big.NewInt(0)
	}
	return ExactDecimal{scaled: new(big.Int).Add(a, b)}
}

func (d ExactDecimal) Sub(o ExactDecimal) (ExactDecimal, error) {
	if d.Cmp(o) < 0 {
		return ExactDecimal{}, errors.New("negative delta")
	}
	return ExactDecimal{scaled: new(big.Int).Sub(d.scaled, o.scaled)}, nil
}

// String formats ExactDecimal cleanly without trailing fractional zeroes (e.g. "42", "125.5").
func (d ExactDecimal) String() string {
	if d.scaled == nil || d.scaled.Sign() == 0 {
		return "0"
	}
	q, r := new(big.Int).QuoRem(d.scaled, bigScale, new(big.Int))
	if r.Sign() == 0 {
		return q.String()
	}
	frac := fmt.Sprintf("%06d", r.Int64())
	frac = strings.TrimRight(frac, "0")
	return q.String() + "." + frac
}

// SingleWrapDelta computes delta = (2^bitWidth - prev) + curr for an explicitly configured
// unsigned integer counter wraparound when curr < prev and delta <= maxReasonableDelta.
func SingleWrapDelta(prev, curr ExactDecimal, bitWidth uint, maxReasonableDelta ExactDecimal) (ExactDecimal, bool) {
	if bitWidth == 0 || bitWidth > 64 || curr.Cmp(prev) >= 0 {
		return ExactDecimal{}, false
	}
	// Wraparound only applies to integer counters (no fractional part).
	if new(big.Int).Mod(prev.scaled, bigScale).Sign() != 0 || new(big.Int).Mod(curr.scaled, bigScale).Sign() != 0 {
		return ExactDecimal{}, false
	}
	mod := new(big.Int).Lsh(big.NewInt(1), bitWidth)
	modScaled := new(big.Int).Mul(mod, bigScale)
	if prev.scaled.Cmp(modScaled) >= 0 || curr.scaled.Cmp(modScaled) >= 0 {
		return ExactDecimal{}, false
	}
	deltaScaled := new(big.Int).Sub(modScaled, prev.scaled)
	deltaScaled.Add(deltaScaled, curr.scaled)
	delta := ExactDecimal{scaled: deltaScaled}
	if delta.Cmp(maxReasonableDelta) > 0 {
		return ExactDecimal{}, false
	}
	return delta, true
}
