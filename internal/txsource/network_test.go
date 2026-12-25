package txsource

import (
	"reflect"
	"testing"

	"github.com/BSVanon/Anvil/internal/chainnet"
)

// TestProvidersFollowTheNetwork: on testnet the default bases are the
// testnet table's and a provider with no testnet endpoint (BananaBlocks) is
// off unless the operator gives it a base; mainnet keeps every provider.
func TestProvidersFollowTheNetwork(t *testing.T) {
	main, err := NewProviders(DefaultOrder, URLOverrides{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(main.Names(), DefaultOrder) || main.woc.base != chainnet.For(chainnet.Mainnet).WhatsOnChainURL {
		t.Fatalf("mainnet providers %v, woc %s", main.Names(), main.woc.base)
	}
	t.Cleanup(func() { chainnet.SetActive(chainnet.Mainnet) })
	chainnet.SetActive(chainnet.Testnet)
	test, err := NewProviders(DefaultOrder, URLOverrides{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	p := chainnet.For(chainnet.Testnet)
	if !reflect.DeepEqual(test.Names(), []string{WhatsOnChain, Bitails}) || test.woc.base != p.WhatsOnChainURL ||
		test.clients[1].base != p.BitailsURL {
		t.Fatalf("testnet providers %v, woc %s", test.Names(), test.woc.base)
	}
	withBase, err := NewProviders(DefaultOrder, URLOverrides{BananaBlocks: "https://banana.example"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(withBase.Names(), DefaultOrder) {
		t.Fatalf("an operator base did not turn the provider on: %v", withBase.Names())
	}
}
