// Package ids generates time-sortable job identifiers (ULID-style, Crockford base32).
package ids

import (
	"crypto/rand"
	"strings"
	"sync"
	"time"
)

const alphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// Prefix is prepended to every job ID so IDs are easy to recognise in logs.
const Prefix = "dfr_"

var (
	mu      sync.Mutex
	lastMs  uint64
	lastRnd [10]byte
)

// New returns a new ID like "dfr_01JFX3K9Q8T4C2M7ZP6R5W1N0B".
// IDs generated later sort after IDs generated earlier (monotonic within a millisecond).
func New() string {
	mu.Lock()
	defer mu.Unlock()
	ms := uint64(time.Now().UnixMilli())
	var rnd [10]byte
	if ms == lastMs {
		rnd = lastRnd
		for i := 9; i >= 0; i-- { // increment
			rnd[i]++
			if rnd[i] != 0 {
				break
			}
		}
	} else {
		_, _ = rand.Read(rnd[:])
	}
	lastMs, lastRnd = ms, rnd

	var b [16]byte
	b[0] = byte(ms >> 40)
	b[1] = byte(ms >> 32)
	b[2] = byte(ms >> 24)
	b[3] = byte(ms >> 16)
	b[4] = byte(ms >> 8)
	b[5] = byte(ms)
	copy(b[6:], rnd[:])
	return Prefix + encode(b)
}

func encode(b [16]byte) string {
	// 128 bits -> 26 base32 chars (first char carries 3 bits).
	var sb strings.Builder
	sb.Grow(26)
	var acc uint64
	var bits uint
	// process from the most significant bit; pad 2 leading zero bits (130 = 26*5).
	bits = 2
	for _, x := range b {
		acc = acc<<8 | uint64(x)
		bits += 8
		for bits >= 5 {
			bits -= 5
			sb.WriteByte(alphabet[(acc>>bits)&31])
		}
	}
	return sb.String()
}

// Valid reports whether s looks like an ID produced by New.
func Valid(s string) bool {
	if !strings.HasPrefix(s, Prefix) || len(s) != len(Prefix)+26 {
		return false
	}
	for _, c := range s[len(Prefix):] {
		if !strings.ContainsRune(alphabet, c) {
			return false
		}
	}
	return true
}
