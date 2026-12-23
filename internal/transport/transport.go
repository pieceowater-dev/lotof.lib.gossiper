package transport

import "context"

type Transport interface {
	CreateClient(clientConstructor any) (any, error)
	// Send calls a client method by its name.
	//
	// Deprecated: a misspelled method name fails only at run time. Call the
	// generated typed client directly (gossiper.NewClient gives one with the
	// platform defaults); Send keeps working until the services have moved.
	Send(ctx context.Context, client any, serviceMethod string, request any) (any, error)
}

type Type string

const (
	GRPC Type = "grpc"
)

type Factory struct{}

func NewFactory() *Factory {
	return &Factory{}
}

func (f *Factory) CreateTransport(transportType Type, address string) Transport {
	switch transportType {
	case GRPC:
		return NewGRPCTransport(address)
	default:
		return nil
	}
}
