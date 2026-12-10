package keys

import (
	"io"

	"go.sia.tech/core/blake2b"
	"go.sia.tech/core/types"
	"golang.org/x/crypto/hkdf"
)

func DerivePrivateKey(key types.PrivateKey, purpose string) types.PrivateKey {
	buf := Derive(key[:], []byte(purpose), nil, 32)
	defer clear(buf)
	return types.NewPrivateKeyFromSeed(buf)
}

func Derive(key []byte, salt []byte, domain []byte, n int) []byte {
	buf := make([]byte, n)
	hkdf := hkdf.New(blake2b.New256, key, salt, domain)
	if _, err := io.ReadFull(hkdf, buf); err != nil {
		panic(err)
	}
	return buf
}
