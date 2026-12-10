package siastorage

import (
	"crypto/cipher"
	"encoding/binary"
	"io"
	"math"
	"sync"

	"golang.org/x/crypto/chacha20"
	"lukechampine.com/frand"
)

type rekeyStream struct {
	key     []byte
	c       *chacha20.Cipher
	nonce   [24]byte
	nonce64 uint64

	counter uint64
}

const (
	maxBytesPerNonce = 64 * math.MaxUint32
)

func (rs *rekeyStream) XORKeyStream(dst, src []byte) {
	if len(src) == 0 {
		return
	}

	rs.counter += uint64(len(src))
	if rs.counter < maxBytesPerNonce {
		rs.c.XORKeyStream(dst, src)
		return
	}

	rem := maxBytesPerNonce - (rs.counter - uint64(len(src)))
	rs.c.XORKeyStream(dst[:rem], src[:rem])
	src = src[rem:]
	dst = dst[rem:]

	rs.counter = uint64(len(src))
	rs.nonce64++
	binary.LittleEndian.PutUint64(rs.nonce[16:], rs.nonce64)
	rs.c, _ = chacha20.NewUnauthenticatedCipher(rs.key, rs.nonce[:])

	rs.c.XORKeyStream(dst, src)
}

func newCipherStream(key *[32]byte, nonce [24]byte, offset uint64) *rekeyStream {
	nonce64 := offset / maxBytesPerNonce
	offset %= maxBytesPerNonce
	skip := int(offset % 64)

	c, _ := chacha20.NewUnauthenticatedCipher(key[:], nonce[:])
	c.SetCounter(uint32(offset / 64))
	if skip > 0 {
		var discard [64]byte
		c.XORKeyStream(discard[:skip], discard[:skip])
	}
	return &rekeyStream{
		key:     key[:],
		c:       c,
		nonce:   nonce,
		nonce64: nonce64,
		counter: offset,
	}
}

func newV0CipherStream(key *[32]byte, offset uint64) *rekeyStream {
	var nonce [24]byte
	binary.LittleEndian.PutUint64(nonce[16:], offset/maxBytesPerNonce)
	return newCipherStream(key, nonce, offset)
}

func newV1CipherStream(dataKey, slabKey *[32]byte, offset uint64) *rekeyStream {
	var nonce [24]byte
	copy(nonce[:], slabKey[:])
	return newCipherStream(dataKey, nonce, offset)
}

type slabKeySource struct {
	mu   sync.Mutex
	keys [][32]byte
}

func (s *slabKeySource) key(slabIndex int) [32]byte {
	s.mu.Lock()
	defer s.mu.Unlock()

	for len(s.keys) <= slabIndex {
		s.keys = append(s.keys, frand.Entropy256())
	}
	return s.keys[slabIndex]
}

type slabEncryptReader struct {
	r         io.Reader
	dataKey   *[32]byte
	slabKeys  *slabKeySource
	slabSize  uint64
	offset    uint64
	slabIndex int
	stream    cipher.Stream
}

func encryptV1(dataKey *[32]byte, r io.Reader, slabKeys *slabKeySource, slabSize, offset uint64) io.Reader {
	return &slabEncryptReader{
		r:         r,
		dataKey:   dataKey,
		slabKeys:  slabKeys,
		slabSize:  slabSize,
		offset:    offset,
		slabIndex: -1,
	}
}

func (r *slabEncryptReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}

	slabIndex := int(r.offset / r.slabSize)
	slabOffset := r.offset % r.slabSize
	if r.stream == nil || r.slabIndex != slabIndex {
		slabKey := r.slabKeys.key(slabIndex)
		r.stream = newV1CipherStream(r.dataKey, &slabKey, slabOffset)
		r.slabIndex = slabIndex
	}

	p = p[:min(uint64(len(p)), r.slabSize-slabOffset)]
	n, err := r.r.Read(p)
	r.stream.XORKeyStream(p[:n], p[:n])
	r.offset += uint64(n)
	return n, err
}
