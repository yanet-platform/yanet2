module github.com/yanet-platform/yanet2

go 1.27.1

require (
	github.com/c2h5oh/datasize v0.0.0-20231215233829-aa82cc1e6500
	github.com/cenkalti/backoff/v5 v5.0.3
	github.com/ebitengine/purego v0.11.3
	github.com/gobwas/glob v0.2.3
	github.com/golang/protobuf v1.5.4 // Somehow, it's used in the package build process for ubuntu 22.04
	github.com/google/flatbuffers v26.12.11+incompatible
	github.com/google/go-cmp v0.7.0
	github.com/gopacket/gopacket v1.6.1
	github.com/klauspost/compress v1.18.6
	github.com/santhosh-tekuri/jsonschema/v6 v6.0.2
	github.com/scalalang2/golang-fifo v1.2.0
	github.com/siderolabs/grpc-proxy v0.5.2
	github.com/spf13/cobra v1.10.2
	github.com/stretchr/testify v1.11.1
	github.com/stripe/krl v0.0.0-20250403164848-fcf8101b2f53
	github.com/vishvananda/netlink v1.3.1
	github.com/yanet-platform/xnetip v0.2.0
	go.uber.org/zap v1.28.0
	golang.org/x/crypto v0.48.0
	golang.org/x/sync v0.19.0
	golang.org/x/sys v0.41.0
	golang.org/x/term v0.40.0
	golang.org/x/text v0.34.0
	google.golang.org/grpc v1.80.0
	google.golang.org/protobuf v1.36.11
	gopkg.in/yaml.v3 v3.0.1
	pgregory.net/rapid v1.3.0
)

require (
	github.com/davecgh/go-spew v1.1.1 // indirect
	github.com/hashicorp/errwrap v1.1.0 // indirect
	github.com/hashicorp/go-multierror v1.1.1 // indirect
	github.com/inconshreveable/mousetrap v1.1.0 // indirect
	github.com/pmezard/go-difflib v1.0.0 // indirect
	github.com/spf13/pflag v1.0.9 // indirect
	github.com/vishvananda/netns v0.0.5 // indirect
	go.uber.org/multierr v1.11.0 // indirect
	golang.org/x/net v0.50.0 // indirect
	google.golang.org/genproto/googleapis/rpc v0.0.0-20260120221211-b8f7ae30c516 // indirect
)
