package federation

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"sync"
	"time"
)

// NewUUID returns a UUIDv7 (RFC 9562) in canonical lowercase form.
//
// Version 7 rather than 4 because the first 48 bits are a millisecond
// timestamp, which makes these identifiers sort by creation time. That matters
// for the indexes they sit in: envelope ids, thread ids and message ids are all
// inserted in roughly ascending order, so a B-tree appends rather than splits.
//
// Ids are also monotonic within this process: two made in the same
// millisecond sort in the order they were made, which RFC 5.5 relies on to
// order messages sent in the same second.
func NewUUID() (string, error) {
	return uuids.next(time.Now())
}

// uuids is the process-wide generator behind NewUUID.
var uuids uuidGenerator

// uuidGenerator makes monotonic UUIDv7s with the fixed-length dedicated
// counter of RFC 9562 section 6.2, method 1: the 12 bits of rand_a hold a
// counter that starts at a random value in its lower half each new
// millisecond and is incremented for every further id in that millisecond.
// Starting in the lower half leaves at least 2048 ids per millisecond before
// the counter rolls over; when it does, the timestamp is moved one millisecond
// ahead, as section 6.2 allows, so order is kept. A clock that goes back is
// treated as still being the last millisecond seen, for the same reason. The
// 62 bits of rand_b stay random, so ids from different processes do not
// collide.
type uuidGenerator struct {
	mu      sync.Mutex
	millis  uint64
	counter uint16
}

const uuidCounterMax = 0x0fff

// next makes the next id for a given moment, so a test can choose it.
func (g *uuidGenerator) next(at time.Time) (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate uuid: %w", err)
	}
	// A fresh counter seed: 11 random bits, so the top bit of the 12 is zero.
	seed := binary.BigEndian.Uint16(b[6:8]) & 0x07ff

	g.mu.Lock()
	now := uint64(at.UnixMilli())
	switch {
	case now > g.millis:
		g.millis, g.counter = now, seed
	case g.counter < uuidCounterMax:
		g.counter++
	default:
		g.millis++
		g.counter = seed
	}
	millis, counter := g.millis, g.counter
	g.mu.Unlock()

	// 48-bit big-endian timestamp in the first six bytes.
	binary.BigEndian.PutUint16(b[0:2], uint16(millis>>32))
	binary.BigEndian.PutUint32(b[2:6], uint32(millis))
	// Version 7 in the high nibble of byte 6 and the counter in the 12 bits
	// after it (rand_a); RFC 4122 variant in byte 8.
	binary.BigEndian.PutUint16(b[6:8], 0x7000|counter)
	b[8] = (b[8] & 0x3f) | 0x80

	dst := make([]byte, 36)
	hex.Encode(dst[0:8], b[0:4])
	dst[8] = '-'
	hex.Encode(dst[9:13], b[4:6])
	dst[13] = '-'
	hex.Encode(dst[14:18], b[6:8])
	dst[18] = '-'
	hex.Encode(dst[19:23], b[8:10])
	dst[23] = '-'
	hex.Encode(dst[24:36], b[10:16])
	return string(dst), nil
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func base64Std(data []byte) string {
	return base64.StdEncoding.EncodeToString(data)
}

// readCapped reads at most n bytes, for response bodies that only ever go into
// a log line.
func readCapped(r io.Reader, n int64) (string, error) {
	buf, err := io.ReadAll(io.LimitReader(r, n))
	return string(buf), err
}
