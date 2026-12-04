package stream

import "github.com/braedonsaunders/ether/internal/disc"

// EngineFactory returns a disc.Factory suitable for registering BD-J stream
// mode with DM1's disc session service (e.g. stream.EngineFactory(bdj.Factory(cfg), opts...)).
func EngineFactory(factory SidecarFactory, opts ...Option) disc.Factory {
	return func() disc.Engine {
		return NewEngine(factory, opts...)
	}
}
