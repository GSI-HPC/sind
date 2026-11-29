// SPDX-License-Identifier: LGPL-3.0-or-later

package nodefold

import (
	"strconv"
	"strings"

	"github.com/GSI-HPC/go-nodeset"
)

// Parts splits a node set at its commas that are not in brackets, as
// worker-[0-1,4],controller into worker-[0-1,4] and controller.
func Parts(s string) []string {
	var parts []string
	depth, from := 0, 0
	for i, r := range s {
		switch {
		case r == '[':
			depth++
		case r == ']' && depth > 0:
			depth--
		case r == ',' && depth == 0:
			parts = append(parts, s[from:i])
			from = i + 1
		}
	}
	return append(parts, s[from:])
}

// Bound returns at least the number of hosts that the node set part names
// and false when that is more than limit, without expanding it: the sum,
// over its terms, which the operators ! & ^ of go-nodeset join, of the
// product of the sizes of their brackets. go-nodeset expands each range as
// it parses it, so that a short part, such as worker-[0-999999], costs
// memory before its size shows; Bound tells it first. A part whose bracket
// does not close, or whose range does not parse, is false.
func Bound(part string, limit int) (int, bool) {
	total := 0
	for _, term := range strings.FieldsFunc(part, func(r rune) bool { return strings.ContainsRune("!&^ ", r) }) {
		n, ok := termBound(term, limit-total)
		if !ok {
			return 0, false
		}
		total += n
	}
	return total, true
}

// termBound is Bound of a term without operators: the product of the
// sizes of its brackets.
func termBound(term string, limit int) (int, bool) {
	n := 1
	for rest := term; ; {
		open := strings.IndexByte(rest, '[')
		if open < 0 {
			return n, n <= limit
		}
		end := strings.IndexByte(rest[open:], ']')
		if end < 0 {
			return 0, false
		}
		k, ok := rangeSize(rest[open+1:open+end], limit)
		if !ok || k > limit/n {
			return 0, false
		}
		n *= k
		rest = rest[open+end+1:]
	}
}

// rangeSize returns at least the number of values of the ranges of a
// bracket, such as 0-3,7 or 0-8/2, and false when that is more than limit
// or a range does not parse.
func rangeSize(ranges string, limit int) (int, bool) {
	n := 0
	for _, r := range strings.Split(ranges, ",") {
		r, _, _ = strings.Cut(r, "/")
		k := 1
		if lo, hi, ok := strings.Cut(r, "-"); ok {
			a, errA := strconv.Atoi(lo)
			b, errB := strconv.Atoi(hi)
			if errA != nil || errB != nil || a < 0 || b < a {
				return 0, false
			}
			k = b - a + 1
		}
		if k > limit-n {
			return 0, false
		}
		n += k
	}
	return n, true
}

// Expand returns the names of the hosts that the node set part names, as
// worker-0 and worker-1 for worker-[0-1], and false when it names more
// than limit or does not parse.
func Expand(part string, limit int) ([]string, bool) {
	if _, ok := Bound(part, limit); !ok {
		return nil, false
	}
	set, err := nodeset.Parse(part)
	if err != nil {
		return nil, false
	}
	return set.Expand(), true
}
