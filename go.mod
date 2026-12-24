module github.com/TesseraStorage/tessera-cli

go 1.26.0

require (
	github.com/decred/dcrd/dcrec/secp256k1/v4 v4.4.1
	github.com/go-git/go-billy/v5 v5.9.2
	github.com/hanwen/go-fuse/v2 v2.12.1
	github.com/willscott/go-nfs v0.1.0
	github.com/willscott/go-nfs-client v0.0.0-20261119163802-435f28074572
	go.sia.tech/core v0.22.2
	go.sia.tech/coreutils v0.25.7
	go.sia.tech/indexd v0.4.3-0.20260811102619-b064dc9575d1
	go.sia.tech/siastorage v0.2.0
	go.uber.org/zap v1.28.0
	golang.org/x/crypto v0.61.0
	golang.org/x/net v0.65.0
	golang.org/x/sys v0.51.0
	golang.org/x/term v0.49.0
	golang.org/x/text v0.45.0
	rsc.io/qr v0.2.0
)

// Tessera forks. indexd is pinned to a merged commit of the private
// TesseraStorage/tessera-indexd repository; siastorage is a checkout of the
// private siastorage fork placed next to this repository. Both are required:
// a dependency's own replace directives are ignored, and the siastorage fork
// calls appClient.ObjectHosts, which exists only in the indexd fork. Builds
// use the committed vendor/ tree, so neither needs to be reachable; see
// TESTING.md, section 2.
// Upload host recovery matches github.com/TesseraStorage/tessera-sdk-go
// 77de842eedae015b623c1cf33cfee105d406c919. See TESTING.md.
replace go.sia.tech/siastorage => ../siastorage

replace go.sia.tech/indexd => github.com/TesseraStorage/tessera-indexd v0.8.1-0.20261224180155-bbfa8a4fb495

require (
	github.com/bytedance/gopkg v0.1.3 // indirect
	github.com/bytedance/sonic v1.16.0 // indirect
	github.com/bytedance/sonic/loader v0.5.3 // indirect
	github.com/cloudwego/base64x v0.1.6 // indirect
	github.com/dunglas/httpsfv v1.1.1 // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/hashicorp/golang-lru/v2 v2.0.7 // indirect
	github.com/julienschmidt/httprouter v1.3.0 // indirect
	github.com/klauspost/compress v1.20.5 // indirect
	github.com/klauspost/cpuid/v2 v2.3.0 // indirect
	github.com/klauspost/reedsolomon v1.14.2 // indirect
	github.com/oschwald/geoip2-golang v1.13.0 // indirect
	github.com/oschwald/maxminddb-golang v1.13.1 // indirect
	github.com/quic-go/qpack v0.6.0 // indirect
	github.com/quic-go/quic-go v0.66.1-0.20261206062329-6b89a2d7a583 // indirect
	github.com/quic-go/webtransport-go v0.14.0 // indirect
	github.com/rasky/go-xdr v0.0.0-20170124162913-1a41d1a06c93 // indirect
	github.com/twitchyliquid64/golang-asm v0.15.1 // indirect
	go.sia.tech/jape v0.14.5 // indirect
	go.sia.tech/mux v1.6.0 // indirect
	go.uber.org/multierr v1.11.0 // indirect
	golang.org/x/arch v0.0.0-20210923205945-b76863e36670 // indirect
	golang.org/x/time v0.16.0 // indirect
	golang.org/x/tools v0.54.0 // indirect
	lukechampine.com/frand v1.5.1 // indirect
)
