package api

import "net/http"

// channelMethodName is the payment-channel method as the discovery documents
// name it (CH2-G): the draft's protocol identifier.
const channelMethodName = "bsv-channel/v1"

// paymentMethods reports the payment schemes this server advertises. The
// channel method is listed only while the operator has channels enabled.
func (s *Server) paymentMethods() []string {
	methods := []string{"BRC-121", "X-Bsv-Payment"}
	if s.channelService() != nil {
		methods = append(methods, channelMethodName)
	}
	return methods
}

// channelDiscovery is the payment-channel entry of the discovery documents:
// the method, the terms URL and the request headers. It is nil while channels
// are off, so the documents carry no channel entry at all.
func (s *Server) channelDiscovery(r *http.Request) map[string]interface{} {
	if s.channelService() == nil {
		return nil
	}
	return map[string]interface{}{
		"method":  channelMethodName,
		"terms":   s.channelTermsURL(r),
		"headers": []string{headerChannelID, headerChannelSeq, headerChannelAmount, headerChannelSig},
		"offer":   []string{headerChannelAccept, headerChannelTerms},
		"answer":  []string{headerChannelBalance, headerChannelError},
	}
}
