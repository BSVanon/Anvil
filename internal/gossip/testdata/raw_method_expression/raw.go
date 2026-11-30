package raw_method_expression

import "github.com/BSVanon/Anvil/internal/gossip"

var rawSend = (*gossip.ServerWSTransport).Send
