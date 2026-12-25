package chainnet

import (
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/script/interpreter/scriptflag"
	"github.com/libsv/go-p2p/wire"
)

// Sources for the chain values below. The BSV node's own parameters
// (bitcoin-sv src/chainparams.cpp) are mirrored by the BSV Association's Go
// node code, read here at the versions this module cache holds:
//
//   - go-chaincfg v1.7.1 params.go (MainNetParams, TestNetParams) and
//     genesis.go: P2P magic, DNS seed, port, genesis header, powLimit,
//     DaaForkHeight, ReduceMinDifficulty, address version bytes;
//   - go-wire v1.5.2 protocol.go: MainNet 0xe8f3e1e3, TestNet 0xf4f3e5f4,
//     the same values as libsv go-p2p's wire.MainNet and wire.TestNet3;
//   - teranode v0.16.1 services/blockchain/Difficulty.go: the testnet
//     minimum-difficulty rule (a block more than 2 x 600 seconds after its
//     parent may claim powLimit), "matches bitcoin-sv's pow.cpp";
//   - go-sdk v1.7.10 scriptflag heights.go and overlay/lookup resolver.go:
//     script activation heights and the default SLAP tracker sets.
//
// Provider testnet bases are set only where the canonical SDKs name one (see
// testnetParams); every other testnet provider is empty. UNCERTAIN: no
// provider's own documentation was read for them (docs/operator/network.md,
// "Provider sources").

func mainnetParams() Params {
	return Params{
		Network:  Mainnet,
		WireNet:  wire.MainNet,
		P2PSeeds: []string{"seed.bitcoinsv.io:8333", "seed.satoshisvision.network:8333"},
		Genesis: Genesis{
			Version:    1,
			MerkleRoot: "4a5e1e4baab89f3a32518a88c31bc87f618f76673e2cc77ab2127b7afdeda33b",
			Time:       1231006505,
			Bits:       0x1d00ffff,
			Nonce:      2083236893,
			Hash:       "000000000019d6689c085ae165831e934ff763ae46a2a6c172b3f1b60a8ce26f",
		},
		PowLimit: "00000000ffffffffffffffffffffffffffffffffffffffffffffffffffffffff",
		// Block 976000; see internal/headers/rules.go for how it was chosen
		// and the three sources that agree on its hash.
		Checkpoint:          Checkpoint{Height: 976000, Hash: "00000000000000000410f3a9b647da18f6421063b9a9a0c34889037d7fddee8f"},
		RuleFrom:            976000,
		DAAHeight:           504031,
		MinDifficultyBlocks: false,
		ScriptHeights:       scriptflag.MainNetActivationHeights,
		AddressVersion:      0x00,
		WalletNetwork:       "main",
		OverlayNetwork:      overlay.NetworkMainnet,
		ChaintracksNetwork:  "main",
		PaymentNetwork:      "bsv-mainnet",
		DefaultTopic:        "anvil:mainnet",
		ARCURL:              "https://arc.gorillapool.io",
		BSVBroadcasterURL:   "https://broadcast.bsvblockchain.tech",
		WhatsOnChainURL:     "https://api.whatsonchain.com/v1/bsv/main",
		BitailsURL:          "https://api.bitails.io",
		BananaBlocksURL:     "https://bananablocks.com/api/v1",
		SLAPTrackers:        append([]string(nil), lookup.DEFAULT_SLAP_TRACKERS...),
	}
}

func testnetParams() Params {
	return Params{
		Network:  Testnet,
		WireNet:  wire.TestNet3,
		P2PSeeds: []string{"testnet-seed.bitcoinsv.io:18333"},
		// The testnet3 genesis block: mainnet's coinbase and merkle root with
		// its own time and nonce.
		Genesis: Genesis{
			Version:    1,
			MerkleRoot: "4a5e1e4baab89f3a32518a88c31bc87f618f76673e2cc77ab2127b7afdeda33b",
			Time:       1296688602,
			Bits:       0x1d00ffff,
			Nonce:      414098458,
			Hash:       "000000000933ea01ad0ee984209779baaec3ced90fa3f408719526f8d77f4943",
		},
		PowLimit: "00000000ffffffffffffffffffffffffffffffffffffffffffffffffffffffff",
		// The checkpoint is the genesis block, which anchors the floor. The fixed
		// blocks beyond it (Checkpoints, below) are go-chaincfg v1.7.1's
		// TestNetParams.Checkpoints, the BSV Association's own list, copied
		// height for height and hash for hash from params.go lines 571 to 589
		// of that module; each entry names its line. Only height 546 also
		// lies in the recorded headers (testdata/testnet_0_547.bin) and was
		// checked against them (TestTestnetHeadersValidateFromGenesis passes
		// through it with the checkpoint enforced). The other 18 rest on
		// go-chaincfg alone and were not checked against a second source.
		// They stop a fresh store from keeping a chain of minimum-difficulty-only
		// headers that forks below the highest checkpoint.
		Checkpoint: Checkpoint{Height: 0, Hash: "000000000933ea01ad0ee984209779baaec3ced90fa3f408719526f8d77f4943"},
		Checkpoints: []Checkpoint{
			{Height: 546, Hash: "000000002a936ca763904c3c35fce2f3556c559c0214345d31b1bcebf76acb70"},     // go-chaincfg v1.7.1 params.go:571; also recorded headers (testdata/testnet_0_547.bin)
			{Height: 100000, Hash: "00000000009e2958c15ff9290d571bf9459e93b19765c6801ddeccadbb160a1e"},  // go-chaincfg v1.7.1 params.go:572
			{Height: 200000, Hash: "0000000000287bffd321963ef05feab753ebe274e1d78b2fd4e2bfe9ad3aa6f2"},  // go-chaincfg v1.7.1 params.go:573
			{Height: 300001, Hash: "0000000000004829474748f3d1bc8fcf893c88be255e6d7f571c548aff57abf4"},  // go-chaincfg v1.7.1 params.go:574
			{Height: 400002, Hash: "0000000005e2c73b8ecb82ae2dbc2e8274614ebad7172b53528aba7501f5a089"},  // go-chaincfg v1.7.1 params.go:575
			{Height: 500011, Hash: "00000000000929f63977fbac92ff570a9bd9e7715401ee96f2848f7b07750b02"},  // go-chaincfg v1.7.1 params.go:576
			{Height: 600002, Hash: "000000000001f471389afd6ee94dcace5ccc44adc18e8bff402443f034b07240"},  // go-chaincfg v1.7.1 params.go:577
			{Height: 700000, Hash: "000000000000406178b12a4dea3b27e13b3c4fe4510994fd667d7c1e6a3f4dc1"},  // go-chaincfg v1.7.1 params.go:578
			{Height: 800010, Hash: "000000000017ed35296433190b6829db01e657d80631d43f5983fa403bfdb4c1"},  // go-chaincfg v1.7.1 params.go:579
			{Height: 900000, Hash: "0000000000356f8d8924556e765b7a94aaebc6b5c8685dcfa2b1ee8b41acd89b"},  // go-chaincfg v1.7.1 params.go:580
			{Height: 1000007, Hash: "00000000001ccb893d8a1f25b70ad173ce955e5f50124261bbbc50379a612ddf"}, // go-chaincfg v1.7.1 params.go:581
			{Height: 1100000, Hash: "00000000001c2fb9880485b1f3d7b0ffa9fabdfd0cf16e29b122bb6275c73db0"}, // go-chaincfg v1.7.1 params.go:582
			{Height: 1200000, Hash: "00000000d91bdbb5394bcf457c0f0b7a7e43eb978e2d881b6c2a4c2756abc558"}, // go-chaincfg v1.7.1 params.go:583
			{Height: 1300000, Hash: "00000000000000f7569d4d0af19d8d0b59bb0b1a989caf0f552afb5c00d38fbf"}, // go-chaincfg v1.7.1 params.go:584
			{Height: 1400000, Hash: "000000000000008f84faa5afa3e30bce81599108f932eabdf9ee3d39bb225e5b"}, // go-chaincfg v1.7.1 params.go:585
			{Height: 1500000, Hash: "00000000000005a00d805e3555e53f18c6276cb5ddc90a3ceeaeaf03bb2fdbea"}, // go-chaincfg v1.7.1 params.go:586
			{Height: 1600000, Hash: "000000000000133137efc60aab38163c0d032d651826ccbda90b169f3bcec6dd"}, // go-chaincfg v1.7.1 params.go:587
			{Height: 1700000, Hash: "000000000004862daef0df15508b0a88efb75faa5be0c521409a29832e23d07c"}, // go-chaincfg v1.7.1 params.go:588
			{Height: 1730000, Hash: "00000000000e61efa6a236cd94662eefc814a24affb9f24b002ebc4b018e4256"}, // go-chaincfg v1.7.1 params.go:589
		},
		// The difficulty floor and the difficulty check apply above the DAA
		// height, where the cw-144 algorithm bounds a header's work. Below it
		// testnet's history has the 2016-block retarget and the emergency
		// adjustment, which the floor does not model.
		RuleFrom:            1188697,
		DAAHeight:           1188697,
		MinDifficultyBlocks: true,
		ScriptHeights:       scriptflag.TestNetActivationHeights,
		AddressVersion:      0x6f,
		WalletNetwork:       "test",
		OverlayNetwork:      overlay.NetworkTestnet,
		ChaintracksNetwork:  "test",
		PaymentNetwork:      "bsv-testnet",
		DefaultTopic:        "anvil:testnet",
		// go-wallet-toolbox v0.192.3 defs/services.go ArcTestURL; Anvil's ARC
		// client adds the /v1 path itself, as it does for the mainnet base.
		// The toolbox pairs it with a public token (ArcTestToken); Anvil
		// sends none unless arc.api_key is set (network.md).
		ARCURL:            "https://arc-test.taal.com",
		BSVBroadcasterURL: "",
		// WhatsOnChain's API is /v1/bsv/{main|test}; the canonical SDKs
		// (go-wallet-toolbox, ts-sdk WhatsOnChain chain tracker) build the
		// testnet base this way.
		WhatsOnChainURL: "https://api.whatsonchain.com/v1/bsv/test",
		// go-wallet-toolbox v0.192.3 services/internal/bitails/constants.go
		// TestnetURL.
		BitailsURL:      "https://test-api.bitails.io",
		BananaBlocksURL: "",
		SLAPTrackers:    append([]string(nil), lookup.DEFAULT_TESTNET_SLAP_TRACKERS...),
	}
}
