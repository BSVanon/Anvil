package local_interface_send

import (
	"context"

	"github.com/bsv-blockchain/go-sdk/auth"
)

type rawSender interface {
	Send(context.Context, *auth.AuthMessage) error
}

func rawSend(ctx context.Context, transport rawSender, message *auth.AuthMessage) error {
	return transport.Send(ctx, message)
}
