package capbox

import (
	"encoding/base64"
	"errors"
	"testing"
)

// A key ID part that only decodes because the decoder skips CR or LF must be
// refused: its receipt spelling would not re-encode to the same script.
func TestTollKeyIDRefusesLineBreakSpellings(t *testing.T) {
	good := base64.StdEncoding.EncodeToString([]byte("part"))
	other := base64.StdEncoding.EncodeToString([]byte("more"))
	bad := []string{
		"YQ==\n Yg==", "YQ==\r Yg==", "YQ==\r\n Yg==", "YQ== \nYg==", "YQ== Yg==\r\n",
		good[:2] + "\n" + good[2:] + " " + other, good + " " + other[:3] + "\r\n" + other[3:],
	}
	for _, item := range bad {
		if validTollKeyID([]byte(item)) {
			t.Errorf("accepted %q", item)
		}
		h := newHarness(t, Options{})
		owner := testOwner(t)
		_, pool := paidTollQueue(t, h, owner, tollItem(1))
		if _, err := h.store.PublishItems(owner, pool, [][]byte{[]byte(item)}); !errors.Is(err, ErrTollScriptInvalid) {
			t.Errorf("publish %q: %v", item, err)
		}
		plain := newPool(t, h.store, owner)
		if _, err := h.store.PublishItems(owner, plain, [][]byte{[]byte(item)}); err != nil {
			t.Fatalf("plain publish %q: %v", item, err)
		}
		if _, _, err := h.store.Create(owner, QueueOptions{
			Mode: ptr(ModePaid), TollSats: ptr(uint64(1)), TollPoolID: ptr(plain),
		}); !errors.Is(err, ErrTollScriptInvalid) {
			t.Errorf("attach %q: %v", item, err)
		}
	}
	if !validTollKeyID([]byte(good + " " + other)) {
		t.Fatal("canonical form refused")
	}
}
