package doctor

// NetworkID is the optional row for a node on a BSV network other than
// mainnet ([bsv] network). It names each default provider or broadcaster
// that is off because the network has no endpoint confirmed in that
// provider's own documentation and the operator set no base for it. It is
// absent on mainnet, where every provider has a default.
const NetworkID = "bsv.network"

func networkDefinition() Definition {
	def := check("bsv", NetworkID,
		"[bsv] network is testnet",
		"ok when every default provider and broadcaster has a testnet endpoint or an operator-set base; warn naming each one that is off (no confirmed testnet endpoint, no operator base); absent on mainnet",
		enumField("network", "testnet"), FieldSchema{Name: "providers_off", Type: FieldStringArray})
	def.Optional = true
	return def
}
