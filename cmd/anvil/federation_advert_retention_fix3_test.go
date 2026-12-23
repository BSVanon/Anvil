package main

import (
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/declared/operations"
)

// A truncated declaration first recovers its names separately. Restoring a
// readable but still refused declaration must bind the pair again, at boot
// and at explicit removal, so removal withdraws the service too.
func TestRetentionRestoredBindingWithdrawsPair(t *testing.T) {
	for _, path := range []string{"legacy", "chosen"} {
		for _, reboot := range []bool{true, false} {
			name := path + "/remove-after-reboot"
			if !reboot {
				name = path + "/remove-before-reboot"
			}
			t.Run(name, func(t *testing.T) {
				f := newRetentionFixture(t, path == "chosen")
				f.boot(0)
				f.mint()
				for _, file := range []string{"declared-adverts.json", "declared-advert-removals.json"} {
					f.removeFile(filepath.Join(f.root, file))
				}
				f.write(f.file, []byte("{"))
				f.boot(0)
				f.sync()
				f.assertPair(f.adv, true)
				f.write(f.file, []byte(strings.Replace(acceptanceDeclaration("51"), "{", `{"future_field":true,`, 1)))
				if reboot {
					f.boot(0)
					if len(f.state.Refused) != 1 {
						t.Fatal("boot did not refuse the restored declaration")
					}
					names, err := operations.ReadAdvertRetention(f.dir)
					if err != nil || !slices.Contains(names, operations.AdvertNames{Manager: "tm_neutral", Service: "ls_neutral"}) {
						t.Fatalf("boot did not bind the restored pair: %+v, %v", names, err)
					}
				}
				f.sync()
				f.assertPair(f.adv, true)
				f.admin(http.MethodDelete, "/admin/topics/tm_neutral")
				f.sync()
				f.assertPair(f.adv, false)
			})
		}
	}
}
