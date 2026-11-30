package interface_send

import (
	"context"

	"github.com/bsv-blockchain/go-sdk/auth"
)

func rawSend(ctx context.Context, transport auth.Transport, message *auth.AuthMessage) error {
	return transport.Send(ctx, message)
}
