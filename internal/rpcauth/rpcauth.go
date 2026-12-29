// Package rpcauth is token authentication and TLS for the gpurun gRPC services (DIST.md §3).
//
// Wire format: every RPC carries metadata "authorization: Bearer <token>".
// Role requirements by service: Coordinator -> RoleWorker, Jobs -> RoleSubmit, Blobs -> either.
//
// Server side (file server.go, owned by the `server` agent):
//
//	type Tokens map[string]Role                       // token -> roles it grants
//	func ServerInterceptors(t Tokens) (grpc.UnaryServerInterceptor, grpc.StreamServerInterceptor)
//	func ServerTLS(certFile, keyFile string) (*tls.Config, error)
//	func ReadTokenFile(path string) (string, error)   // trims whitespace; error if empty
//
// Client side (file client.go, owned by the `client` agent):
//
//	func ClientCreds(token string, requireTLS bool) credentials.PerRPCCredentials
//	func ClientTLS(caFile, serverName string) (*tls.Config, error)  // caFile "" = system roots
package rpcauth

const (
	MetadataKey = "authorization"
	Scheme      = "Bearer "

	// Full-method prefixes of the three services.
	CoordinatorPrefix = "/gpurun.v1.Coordinator/"
	JobsPrefix        = "/gpurun.v1.Jobs/"
	BlobsPrefix       = "/gpurun.v1.Blobs/"
)

// Role is a bit set of what a token may do.
type Role uint8

const (
	RoleWorker Role = 1 << iota
	RoleSubmit
)
