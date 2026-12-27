module github.com/softwarity/plug/cli

// 1.27.4, and not 1.26 like the agent and the e2e modules, because gvisor
// declares that minimum and the netstack is not optional here. An audit read the
// difference as an inconsistency to tidy away; `go mod tidy` puts it straight
// back, silently, because the module graph requires it. Left alone, and said, so
// the next reader does not spend the same half hour.
go 1.27.4

require (
	github.com/modelcontextprotocol/go-sdk v1.9.1
	golang.org/x/crypto v0.62.0
	golang.org/x/net v0.65.0
	golang.org/x/sys v0.51.0
	golang.org/x/term v0.49.0
	golang.zx2c4.com/wireguard v0.0.0-20261024220952-b3bc704ef0ee
	golang.zx2c4.com/wireguard/windows v1.1.1
	// Upgrade with `go get gvisor.dev/gvisor@go`, never @latest. gvisor publishes
	// no tags, and @latest resolves to master, whose pkg/tcpip/stack currently
	// carries a bridge_test.go declaring a different package: the go tool refuses
	// the directory outright ("found packages stack and bridge"). The `go` branch
	// is the one meant for module consumers and builds cleanly.
	gvisor.dev/gvisor v0.0.0-20261227104547-b96ba247c831
)

require (
	github.com/google/btree v1.1.3 // indirect
	github.com/google/jsonschema-go v0.4.4 // indirect
	github.com/segmentio/asm v1.2.1 // indirect
	github.com/segmentio/encoding v0.5.4 // indirect
	github.com/yosida95/uritemplate/v3 v3.0.2 // indirect
	golang.org/x/exp v0.0.0-20261221221335-b60be12c2001 // indirect
	golang.org/x/oauth2 v0.38.0 // indirect
	golang.org/x/sync v0.25.0 // indirect
	golang.org/x/time v0.16.0 // indirect
	golang.zx2c4.com/wintun v0.0.0-20230126152724-0fa3db229ce2 // indirect
)
