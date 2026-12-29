// Package pb holds the generated protobuf and gRPC code for proto/gpurun.proto.
//
// The generated files (*.pb.go) are NOT checked in: run `go generate ./...` (or `make build`)
// before building. Generation needs no pre-installed tools: buf is pinned in tools/go.mod and the
// protoc plugins are `tool` dependencies of the main go.mod, all run through `go tool` (the first
// run downloads them; they are verified by Go's checksum database).
package pb

//go:generate go tool -modfile=../../tools/go.mod buf generate ../../proto --template ../../proto/buf.gen.yaml
