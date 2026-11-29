// SPDX-License-Identifier: LGPL-3.0-or-later

package nodefold

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestParts(t *testing.T) {
	assert.Equal(t, []string{"worker-[0-1,4]", "controller", ""}, Parts("worker-[0-1,4],controller,"))
	assert.Equal(t, []string{"a]", "b"}, Parts("a],b"))
}

func TestBound(t *testing.T) {
	for part, want := range map[string]int{
		"controller":            1,
		"worker-[0-3]":          4,
		"worker-[0-3,7,9-10]":   7,
		"worker-[0-8/2]":        9,
		"rack[1-2]-node[01-10]": 20,
		"worker-[007]":          1,
		"a[0-9]^b[1]":           11,
		"a[0-9]!a[1]":           11,
	} {
		n, ok := Bound(part, 100)
		assert.True(t, ok, part)
		assert.Equal(t, want, n, part)
	}
	for _, part := range []string{
		"worker-[0-100]", "rack[0-9]-node[0-10]", "worker-[0-3", "worker-[3-1]", "worker-[a-b]", "worker-[0-99999999999999999999]",
		"worker-[-1-2]", "worker-[0-60,0-60]", "a[0-60]&b[0-60]",
	} {
		_, ok := Bound(part, 100)
		assert.False(t, ok, part)
	}
}

func TestExpand(t *testing.T) {
	names, ok := Expand("worker-[0-2]", 3)
	assert.True(t, ok)
	assert.Equal(t, []string{"worker-0", "worker-1", "worker-2"}, names)
	_, ok = Expand("worker-[0-3]", 3)
	assert.False(t, ok, "over the limit")
	_, ok = Expand("worker-[0-1]]", 3)
	assert.False(t, ok, "no node set")
	// A part of a million hosts is refused before go-nodeset expands it.
	allocs := testing.AllocsPerRun(1, func() { Expand("worker-[0-999999]", 1<<15) })
	assert.Less(t, allocs, 10.0)
}
