package rpcauth

import (
	"context"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestViewRoleDoesNotGrantGRPC(t *testing.T) {
	tokens := Tokens{"w-tok": RoleWorker, "s-tok": RoleSubmit, "v-tok": RoleView}
	unary, _ := ServerInterceptors(tokens)
	h := func(ctx context.Context, req any) (any, error) { return "ok", nil }
	for _, m := range []string{CoordinatorPrefix + "Session", JobsPrefix + "Submit", BlobsPrefix + "Get", "/x.Y/Z"} {
		_, err := unary(ctxWith("Bearer v-tok"), nil, &grpc.UnaryServerInfo{FullMethod: m}, h)
		if status.Code(err) != codes.PermissionDenied {
			t.Errorf("%s with a view token: %v, want PermissionDenied", m, err)
		}
	}
}

func TestCanViewAndRoleString(t *testing.T) {
	for r, want := range map[Role]bool{0: false, RoleWorker: false, RoleSubmit: true, RoleView: true, RoleWorker | RoleSubmit: true, RoleWorker | RoleView: true} {
		if r.CanView() != want {
			t.Errorf("%v.CanView() = %v", r, !want)
		}
	}
	if s := (RoleSubmit | RoleView).String(); s != "submit+view" {
		t.Errorf("String = %q", s)
	}
	if Role(0).String() != "none" {
		t.Error("none")
	}
}

func TestAuthorizerRoles(t *testing.T) {
	z := NewAuthorizer(Tokens{"a": RoleView, "b": RoleWorker})
	if z.Roles("a") != RoleView || z.Roles("b") != RoleWorker || z.Roles("c") != 0 || z.Roles("") != 0 {
		t.Error("roles")
	}
	if tok, ok := BearerToken("bearer  xyz "); !ok || tok != "xyz" {
		t.Errorf("BearerToken = %q %v", tok, ok)
	}
	for _, bad := range []string{"", "Bearer", "Bearer ", "Basic xyz", "xyz"} {
		if _, ok := BearerToken(bad); ok {
			t.Errorf("BearerToken(%q) accepted", bad)
		}
	}
}
