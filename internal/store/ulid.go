package store

import (
	"crypto/rand"
	"encoding/binary"
	"sync"
	"time"
)

const crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

var (
	ulidMu   sync.Mutex
	lastTime uint64
	lastRand [10]byte
)

// NewULID returns a lexicographically sortable 26-char Crockford Base32 ULID.
func NewULID() string {
	ulidMu.Lock()
	defer ulidMu.Unlock()

	now := uint64(time.Now().UnixMilli())
	var r [10]byte
	if now <= lastTime {
		now = lastTime
		r = lastRand
		for i := len(r) - 1; i >= 0; i-- {
			r[i]++
			if r[i] != 0 {
				break
			}
		}
	} else {
		_, _ = rand.Read(r[:])
	}
	lastTime = now
	lastRand = r

	var raw [16]byte
	var ts [8]byte
	binary.BigEndian.PutUint64(ts[:], now)
	copy(raw[0:6], ts[2:8])
	copy(raw[6:16], r[:])

	var out [26]byte
	// 48-bit timestamp -> 10 chars
	out[0] = crockford[(raw[0]&0xE0)>>5]
	out[1] = crockford[raw[0]&0x1F]
	out[2] = crockford[(raw[1]&0xF8)>>3]
	out[3] = crockford[((raw[1]&0x07)<<2)|((raw[2]&0xC0)>>6)]
	out[4] = crockford[(raw[2]&0x3E)>>1]
	out[5] = crockford[((raw[2]&0x01)<<4)|((raw[3]&0xF0)>>4)]
	out[6] = crockford[((raw[3]&0x0F)<<1)|((raw[4]&0x80)>>7)]
	out[7] = crockford[(raw[4]&0x7C)>>2]
	out[8] = crockford[((raw[4]&0x03)<<3)|((raw[5]&0xE0)>>5)]
	out[9] = crockford[raw[5]&0x1F]

	// 80-bit randomness -> 16 chars
	out[10] = crockford[(raw[6]&0xF8)>>3]
	out[11] = crockford[((raw[6]&0x07)<<2)|((raw[7]&0xC0)>>6)]
	out[12] = crockford[(raw[7]&0x3E)>>1]
	out[13] = crockford[((raw[7]&0x01)<<4)|((raw[8]&0xF0)>>4)]
	out[14] = crockford[((raw[8]&0x0F)<<1)|((raw[9]&0x80)>>7)]
	out[15] = crockford[(raw[9]&0x7C)>>2]
	out[16] = crockford[((raw[9]&0x03)<<3)|((raw[10]&0xE0)>>5)]
	out[17] = crockford[raw[10]&0x1F]
	out[18] = crockford[(raw[11]&0xF8)>>3]
	out[19] = crockford[((raw[11]&0x07)<<2)|((raw[12]&0xC0)>>6)]
	out[20] = crockford[(raw[12]&0x3E)>>1]
	out[21] = crockford[((raw[12]&0x01)<<4)|((raw[13]&0xF0)>>4)]
	out[22] = crockford[((raw[13]&0x0F)<<1)|((raw[14]&0x80)>>7)]
	out[23] = crockford[(raw[14]&0x7C)>>2]
	out[24] = crockford[((raw[14]&0x03)<<3)|((raw[15]&0xE0)>>5)]
	out[25] = crockford[raw[15]&0x1F]

	return string(out[:])
}
