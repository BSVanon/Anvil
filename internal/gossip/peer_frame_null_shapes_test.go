package gossip

import (
	"encoding/json"
	"testing"
)

// Every peer-message type is sent frames whose JSON carries nulls where a
// pointer, slice element or nested object may sit. None may panic, and each
// is dispatched through handleMessage with no recover in between.
func TestPeerMessagesSurviveNullShapes(t *testing.T) {
	types := []MessageType{
		MsgData, MsgTopics, MsgDataRequest, MsgDataResponse, MsgSHIPSync, MsgSlashWarning,
		MsgTxAnnounce, MsgTxRequest, MsgTxResponse, MsgForward, MsgACMEChallenge,
		MsgHomeClaim, MsgHomeRevoke, MsgHomeAck, MsgHomeStatus, MsgHomeCopy, MsgHomeCopyAck,
	}
	shapes := []string{
		`null`, `[]`, `[null]`, `{}`, `""`, `0`,
		`{"envelopes":[null]}`, `{"envelopes":[null,null]}`, `{"topic":"t","envelopes":[null],"hasMore":true,"nextCursor":null}`,
		`{"cursor":null}`, `{"topic":"t","cursor":null,"since":1,"limit":1}`,
		`{"peers":[null]}`, `{"prefixes":[null]}`, `{"prefixes":null}`,
		`{"records":[null]}`, `{"applied":[null]}`, `{"items":[null]}`, `{"items":[{"family":"feed_data","data":null}]}`,
		`{"items":[{"family":"feed_setup","data":{"setup":{"feed":null,"members":[null]}}}]}`,
		`{"items":[{"family":"feed_data","data":{"feed":{"post":null}}}]}`,
		`{"items":[{"family":"message_box","data":{"toll":null}}]}`,
		`{"messageIds":[null],"homes":[null]}`, `{"message":null}`, `{"message":{"body":null},"signature":null}`,
		`{"key":null,"value":null,"expires":null}`, `{"target":null,"reporter":null}`,
	}
	m, senderHex, senderPK := newAuthorizedHandlerTestManager(t)
	defer m.Stop()
	for _, msgType := range types {
		for _, shape := range shapes {
			frame, err := json.Marshal(Message{Type: msgType, Data: json.RawMessage(shape)})
			if err != nil {
				t.Fatal(err)
			}
			func() {
				defer func() {
					if r := recover(); r != nil {
						t.Errorf("type %q panicked on data %s: %v", msgType, shape, r)
					}
				}()
				_ = m.handleMessage(senderHex, senderPK, frame)
			}()
		}
	}
}
