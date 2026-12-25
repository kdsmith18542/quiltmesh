module github.com/kdsmith18542/quiltmesh/daemon

go 1.26.3

toolchain go1.26.12

require (
	github.com/Microsoft/go-winio v0.6.4
	github.com/cloudflare/circl v1.6.5
	github.com/klauspost/compress v1.21.0
	github.com/landlock-lsm/go-landlock v0.11.2
	github.com/pierrec/lz4/v4 v4.2.0
	github.com/yalue/onnxruntime_go v1.21.0
	golang.org/x/text v0.45.0
	lukechampine.com/blake3 v1.5.3
)

require kernel.org/pub/linux/libs/security/libcap/psx v1.2.78 // indirect

require (
	github.com/klauspost/cpuid/v2 v2.0.9 // indirect
	golang.org/x/sys v0.51.0
)
