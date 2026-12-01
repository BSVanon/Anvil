package gossip

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/quick"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"

	"github.com/BSVanon/Anvil/internal/envelope"
)

func TestEnvelopeEgressDecisionFullTable(t *testing.T) {
	privateClass := &classRuntime{sendTopics: []string{"allowed:"}, sendDenyTopics: []string{"allowed:denied:"}, exposure: "private"}
	publicClass := &classRuntime{sendTopics: []string{"allowed:"}, sendDenyTopics: []string{"allowed:denied:"}, exposure: "public"}
	for _, test := range []struct {
		name        string
		floor       envelope.EgressFloor
		destination envelopeDestination
		class       *classRuntime
		topic       string
		want        bool
	}{
		{"public to member", envelope.EgressPublicOK, destinationMember, nil, "any", true},
		{"public to open", envelope.EgressPublicOK, destinationOpen, nil, "any", true},
		{"protected to member", envelope.EgressMembersOnly, destinationMember, nil, "any", true},
		{"protected to open", envelope.EgressMembersOnly, destinationOpen, nil, "any", false},
		{"unknown floor fails closed", envelope.EgressFloor(0), destinationOpen, nil, "any", false},
		{"protected to private class", envelope.EgressMembersOnly, destinationPrivateClass, privateClass, "allowed:item", true},
		{"protected to public class", envelope.EgressMembersOnly, destinationPublicClass, publicClass, "allowed:item", false},
		{"public to private class", envelope.EgressPublicOK, destinationPrivateClass, privateClass, "allowed:item", true},
		{"public to public class", envelope.EgressPublicOK, destinationPublicClass, publicClass, "allowed:item", true},
		{"class allow missing", envelope.EgressPublicOK, destinationPublicClass, &classRuntime{exposure: "public"}, "allowed:item", false},
		{"class deny wins", envelope.EgressPublicOK, destinationPrivateClass, privateClass, "allowed:denied:item", false},
		{"class off topic", envelope.EgressPublicOK, destinationPrivateClass, privateClass, "other:item", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := allowEnvelopeEgress(test.floor, test.destination, test.class, test.topic); got != test.want {
				t.Fatalf("allowEnvelopeEgress() = %t, want %t", got, test.want)
			}
		})
	}
}

func TestEnvelopeIngressAndDestinationClassification(t *testing.T) {
	open := NewManager(ManagerConfig{})
	if got := open.originForPeer("peer"); got.Kind != envelope.SourceOpen || got.Floor != envelope.EgressPublicOK {
		t.Fatalf("open origin = %+v", got)
	}
	closed := NewManager(ManagerConfig{AllowedPeers: []string{"member"}})
	if got := closed.originForPeer("member"); got.Kind != envelope.SourceMember || got.Floor != envelope.EgressMembersOnly {
		t.Fatalf("member origin = %+v", got)
	}
	classes := []PeerClass{
		{Name: "private", Peers: []string{"private-peer"}, ReceiveTopics: []string{"topic:"}},
		{Name: "public", Peers: []string{"public-peer"}, ReceiveTopics: []string{"topic:"}, Exposure: "public"},
	}
	classed := NewManager(ManagerConfig{Classes: classes})
	if got := classed.originForPeer("private-peer"); got.Kind != envelope.SourceClass || got.Floor != envelope.EgressMembersOnly || got.ClassExposure != "private" {
		t.Fatalf("private class origin = %+v", got)
	}
	if got := classed.originForPeer("public-peer"); got.Kind != envelope.SourceClass || got.Floor != envelope.EgressPublicOK || got.ClassExposure != "public" {
		t.Fatalf("public class origin = %+v", got)
	}
	closedClass := NewManager(ManagerConfig{AllowedPeers: []string{"member"}, Classes: classes})
	if got := closedClass.originForPeer("public-peer"); got.Kind != envelope.SourceMember || got.Floor != envelope.EgressMembersOnly {
		t.Fatalf("closed class ingress = %+v", got)
	}
	destination, _ := closedClass.destinationForPeer("public-peer")
	if destination != destinationPublicClass {
		t.Fatalf("closed public class destination = %d", destination)
	}
}

func TestEnvelopeEgressDecisionProperty(t *testing.T) {
	property := func(source, destination, policy, duplicate, pull, path uint8) bool {
		arrival := source % 5
		floor := envelope.EgressPublicOK
		if arrival == 2 || arrival == 3 {
			floor = envelope.EgressMembersOnly
		}
		// Duplicate order is part of the generated state: protected then public
		// remains protected, while public then protected remains public.
		if duplicate%3 == 1 {
			floor = envelope.EgressMembersOnly
		} else if duplicate%3 == 2 {
			floor = envelope.EgressPublicOK
		}
		dest := envelopeDestination(destination % 4)
		class := (*classRuntime)(nil)
		if dest == destinationPrivateClass || dest == destinationPublicClass {
			exposure := "private"
			if dest == destinationPublicClass {
				exposure = "public"
			}
			class = &classRuntime{exposure: exposure}
			if policy%3 != 0 {
				class.sendTopics = []string{"topic:"}
			}
			if policy%3 == 2 {
				class.sendDenyTopics = []string{"topic:denied"}
			}
		}
		topic := "topic:item"
		if policy%3 == 2 {
			topic = "topic:denied:item"
		}
		allowed := allowEnvelopeEgress(floor, dest, class, topic)
		selectedPath := allApplicationSendPaths[int(path)%len(allApplicationSendPaths)]
		if pull%2 == 1 {
			selectedPath = sendCatchUpResponse
		}
		if class != nil {
			allowed = allowed && allowClassEnvelopePath(selectedPath)
		}
		if floor == envelope.EgressMembersOnly && (dest == destinationOpen || dest == destinationPublicClass) && allowed {
			return false
		}
		if floor == envelope.EgressPublicOK && dest == destinationOpen && !allowed {
			return false
		}
		return true
	}
	if err := quick.Check(property, &quick.Config{MaxCount: 2000}); err != nil {
		t.Fatal(err)
	}
}

func TestCatchUpAfterRestartHidesProtectedEnvelopeAndCursor(t *testing.T) {
	path := t.TempDir()
	store, err := envelope.NewStore(path, 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	key, _ := ec.NewPrivateKey()
	makeEnvelope := func(payload string, timestamp int64) *envelope.Envelope {
		env := &envelope.Envelope{Type: "data", Topic: "restart:topic", Payload: payload, Durable: true, Timestamp: timestamp}
		env.Sign(key)
		return env
	}
	visible := makeEnvelope("visible", 1)
	protected := makeEnvelope("protected", 2)
	if err := store.IngestFrom(visible, envelope.OpenOrigin()); err != nil {
		t.Fatal(err)
	}
	if err := store.IngestFrom(protected, envelope.MemberOrigin()); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = envelope.NewStore(path, 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	manager := NewManager(ManagerConfig{Store: store})
	page := manager.queryCatchUpEnvelopes("restart", 1, envelope.PageCursor{}, "open-requester")
	if len(page) != 1 || page[0].Payload != visible.Payload {
		t.Fatalf("open catch-up page = %+v", page)
	}
	cursor := envelope.CursorFor(page[0])
	if cursor == envelope.CursorFor(protected) {
		t.Fatal("open cursor names protected envelope")
	}
}

func TestClassCatchUpProgressesAcrossLongDeniedRun(t *testing.T) {
	store, err := envelope.NewStore(t.TempDir(), 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	key, _ := ec.NewPrivateKey()
	makeEnvelope := func(topic, payload string, timestamp int64) *envelope.Envelope {
		env := &envelope.Envelope{Type: "data", Topic: topic, Payload: payload, Durable: true, Timestamp: timestamp}
		env.Sign(key)
		return env
	}
	visible := makeEnvelope("topic:allowed", "visible", 1)
	if err := store.IngestFrom(visible, envelope.OpenOrigin()); err != nil {
		t.Fatal(err)
	}
	for i := int64(2); i < 702; i++ {
		hidden := makeEnvelope("topic:denied:item", fmt.Sprintf("hidden-%d", i), i)
		if err := store.IngestFrom(hidden, envelope.OpenOrigin()); err != nil {
			t.Fatal(err)
		}
	}
	manager := NewManager(ManagerConfig{Store: store, Classes: []PeerClass{{
		Name: "filtered", Peers: []string{"class-peer"}, ReceiveTopics: []string{"topic:"},
		SendTopics: []string{"topic:"}, SendDenyTopics: []string{"topic:denied:"}, Exposure: "public",
	}}})
	page := manager.queryCatchUpEnvelopes("topic", 1, envelope.PageCursor{}, "class-peer")
	if len(page) != 1 || page[0].Payload != visible.Payload {
		t.Fatalf("class catch-up did not cross denied run: %+v", page)
	}
	if envelope.CursorFor(page[0]) != envelope.CursorFor(visible) {
		t.Fatal("class catch-up cursor did not name its visible envelope")
	}
}

func TestClassCatchUpOpaqueContinuationAdvancesPastWorkBound(t *testing.T) {
	store, err := envelope.NewStore(t.TempDir(), 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	makeEnvelope := func(topic, payload string, timestamp int64) *envelope.Envelope {
		return &envelope.Envelope{
			Type: "data", Topic: topic, Payload: payload, Pubkey: "0123456789abcdef",
			TTL: 3600, Timestamp: timestamp,
		}
	}
	visible := makeEnvelope("topic:allowed", "visible", 1)
	store.StoreEphemeralDirect(visible)
	for i := int64(6501); i >= 2; i-- {
		store.StoreEphemeralDirect(makeEnvelope("topic:denied:item", fmt.Sprintf("hidden-%d", i), i))
	}
	manager := NewManager(ManagerConfig{Store: store, Classes: []PeerClass{{
		Name: "filtered", Peers: []string{"class-peer"}, ReceiveTopics: []string{"topic:"},
		SendTopics: []string{"topic:"}, SendDenyTopics: []string{"topic:denied:"}, Exposure: "public",
	}}})
	page, continuation := manager.queryCatchUpPage("topic", 1, envelope.PageCursor{}, "class-peer")
	if len(page) != 0 || continuation == nil || !strings.HasPrefix(continuation.ID, catchUpContinuationPrefix) {
		t.Fatalf("first bounded page = %d, continuation = %+v", len(page), continuation)
	}
	if continuation.Timestamp != 0 {
		t.Fatalf("opaque cursor leaked a candidate timestamp: %+v", continuation)
	}
	honestLength := len(continuation.ID)
	other := make([]*envelope.PageCursor, 2000)
	var wait sync.WaitGroup
	for i := range other {
		wait.Add(1)
		go func(index int) {
			defer wait.Done()
			other[index] = manager.newCatchUpContinuation(
				fmt.Sprintf("requester-%d", index), "topic", envelope.CursorFor(visible),
			)
		}(i)
	}
	wait.Wait()
	for i, cursor := range other {
		if cursor == nil {
			t.Fatalf("requester %d did not receive a cursor", i)
		}
		if len(cursor.ID) != honestLength {
			t.Fatalf("requester %d cursor length = %d, want %d", i, len(cursor.ID), honestLength)
		}
		if _, ok := manager.resolveCatchUpCursor(fmt.Sprintf("requester-%d", i), "topic", *cursor); !ok {
			t.Fatalf("requester %d lost its cursor under concurrent pressure", i)
		}
	}
	page, continuation = manager.queryCatchUpPage("topic", 1, *continuation, "class-peer")
	if len(page) != 1 || page[0].Payload != visible.Payload || continuation != nil {
		t.Fatalf("continued page = %+v, continuation = %+v", page, continuation)
	}
}

func TestPrivateClassOriginStaysProtectedAfterClassBecomesPublic(t *testing.T) {
	path := t.TempDir()
	store, err := envelope.NewStore(path, 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	key, _ := ec.NewPrivateKey()
	item := &envelope.Envelope{Type: "data", Topic: "topic:item", Payload: "stored", Durable: true, Timestamp: 1}
	item.Sign(key)
	privateClass := &classRuntime{id: 9, exposure: "private", sendTopics: []string{"topic:"}}
	if err := store.IngestFrom(item, envelope.ClassOrigin(privateClass.classID(), privateClass.isPublic())); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = envelope.NewStore(path, 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	publicClass := &classRuntime{id: 9, exposure: "public", sendTopics: []string{"topic:"}}
	if allowEnvelopeEgress(store.OriginFor(item).Floor, destinationPublicClass, publicClass, "topic:item") {
		t.Fatal("editing ingress class to public lifted stored floor")
	}
}

func TestEnvelopeWireFramesMatchV380Golden(t *testing.T) {
	env := &envelope.Envelope{Type: "data", Topic: "wire:test", Payload: "{}", Signature: "sig", Pubkey: "pub", TTL: 60, Timestamp: 7}
	raw, err := env.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	push, err := Encode(MsgData, json.RawMessage(raw))
	if err != nil {
		t.Fatal(err)
	}
	wantPush := `{"type":"data","data":{"type":"data","topic":"wire:test","payload":"{}","signature":"sig","pubkey":"pub","ttl":60,"timestamp":7}}`
	if string(push) != wantPush {
		t.Fatalf("push frame changed:\n got %s\nwant %s", push, wantPush)
	}
	pull, err := Encode(MsgDataResponse, DataResponsePayload{Topic: "wire:", Envelopes: []*envelope.Envelope{env}})
	if err != nil {
		t.Fatal(err)
	}
	wantPull := `{"type":"data_response","data":{"topic":"wire:","envelopes":[{"type":"data","topic":"wire:test","payload":"{}","signature":"sig","pubkey":"pub","ttl":60,"timestamp":7}],"hasMore":false}}`
	if string(pull) != wantPull {
		t.Fatalf("catch-up frame changed:\n got %s\nwant %s", pull, wantPull)
	}
}

func TestOnlyCentralWritersCallToPeer(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	allowed := map[string]bool{"sendApplication": true, "sendControl": true}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		path := filepath.Join(".", entry.Name())
		parsed, parseErr := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if parseErr != nil {
			t.Fatal(parseErr)
		}
		for _, declaration := range parsed.Decls {
			function, ok := declaration.(*ast.FuncDecl)
			if !ok || function.Body == nil {
				continue
			}
			ast.Inspect(function.Body, func(node ast.Node) bool {
				call, ok := node.(*ast.CallExpr)
				if !ok {
					return true
				}
				selector, ok := call.Fun.(*ast.SelectorExpr)
				if ok && selector.Sel.Name == "ToPeer" && !allowed[function.Name.Name] {
					t.Errorf("%s: %s calls ToPeer", entry.Name(), function.Name.Name)
				}
				return true
			})
		}
	}
}
