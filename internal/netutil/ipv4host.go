package netutil

import (
	"encoding/binary"
	"fmt"
	"net/netip"
	"strconv"
	"strings"
)

// CanonicalIPv4Host returns the dotted-quad form of host when host is an IPv4 address written the way
// browsers accept it, such as "2130706433", "0x7f000001", "0177.0.0.1", "127.1", or "127.0.0.1.".
//
// host is a hostname without brackets or port, in any letter case. When host does not end in a number,
// CanonicalIPv4Host returns host unchanged with numeric false and a nil error. Otherwise numeric is true,
// and a spelling that is not a valid IPv4 address, such as "4294967296" or "08.1.1.1", returns an error.
func CanonicalIPv4Host(host string) (canonical string, numeric bool, err error) {
	parts := strings.Split(host, ".")
	if parts[len(parts)-1] == "" {
		if len(parts) == 1 {
			return host, false, nil
		}
		parts = parts[:len(parts)-1]
	}
	if !endsInNumber(parts[len(parts)-1]) {
		return host, false, nil
	}
	addr, err := ipv4FromParts(host, parts)
	if err != nil {
		return "", true, err
	}
	return addr, true, nil
}

// canonicalNumericHost applies CanonicalIPv4Host to a hostname. An IPv6 literal contains ":" and is returned
// unchanged with numeric false, so its embedded IPv4 suffix ("::ffff:127.0.0.1") is never read as a number.
func canonicalNumericHost(host string) (canonical string, numeric bool, err error) {
	if strings.Contains(host, ":") {
		return host, false, nil
	}
	return CanonicalIPv4Host(host)
}

func endsInNumber(label string) bool {
	if rest, ok := hexPrefixRest(label); ok {
		return allBytes(rest, isHexDigit)
	}
	return label != "" && allBytes(label, isDecimalDigit)
}

func ipv4FromParts(host string, parts []string) (string, error) {
	if len(parts) > 4 {
		return "", fmt.Errorf("IPv4 address %q has more than four parts", host)
	}
	last := len(parts) - 1
	var value uint64
	for i, part := range parts {
		if part == "" {
			return "", fmt.Errorf("IPv4 address %q has an empty part", host)
		}
		n, err := parseIPv4Part(part)
		if err != nil {
			return "", fmt.Errorf("IPv4 address %q: %w", host, err)
		}
		if i == last {
			if n >= 1<<(8*(4-i)) {
				return "", fmt.Errorf("IPv4 address %q: last part %q is out of range", host, part)
			}
			value += n
			continue
		}
		if n > 255 {
			return "", fmt.Errorf("IPv4 address %q: part %q exceeds 255", host, part)
		}
		value += n << (8 * (3 - i))
	}

	var be [8]byte
	binary.BigEndian.PutUint64(be[:], value)
	return netip.AddrFrom4([4]byte(be[4:])).String(), nil
}

func parseIPv4Part(part string) (uint64, error) {
	base := 10
	digits := part
	if rest, ok := hexPrefixRest(part); ok {
		if rest == "" {
			return 0, nil
		}
		base, digits = 16, rest
	} else if len(part) > 1 && part[0] == '0' {
		base, digits = 8, part[1:]
	}
	n, err := strconv.ParseUint(digits, base, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid number %q", part)
	}
	return n, nil
}

func hexPrefixRest(s string) (string, bool) {
	if len(s) >= 2 && s[0] == '0' && (s[1] == 'x' || s[1] == 'X') {
		return s[2:], true
	}
	return "", false
}

func allBytes(s string, ok func(byte) bool) bool {
	for i := range len(s) {
		if !ok(s[i]) {
			return false
		}
	}
	return true
}

func isDecimalDigit(c byte) bool {
	return '0' <= c && c <= '9'
}

func isHexDigit(c byte) bool {
	return isDecimalDigit(c) || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F'
}
