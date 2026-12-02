package provenance

import (
	"context"
	"testing"
)

func TestTypedContextMarkers(t *testing.T) {
	ctx := WithIngress(context.Background(), IngressMember)
	if got, ok := IngressFrom(ctx); !ok || got != IngressMember {
		t.Fatalf("ingress = %v, %t", got, ok)
	}
	ctx = WithRequester(ctx, RequesterPublic)
	if got, ok := RequesterFrom(ctx); !ok || got != RequesterPublic {
		t.Fatalf("requester = %v, %t", got, ok)
	}
	if !IsPublicRequest(ctx) {
		t.Fatal("public requester was not recognized")
	}
	if _, ok := IngressFrom(WithIngress(ctx, Ingress(255))); ok {
		t.Fatal("invalid ingress marker was accepted")
	}
}
