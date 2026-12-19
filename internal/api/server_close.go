package api

// Close stops BRC-31 session and payment maintenance and closes payment-owned
// durable stores.
func (s *Server) Close() {
	if s == nil {
		return
	}
	if s.brc31Sessions != nil {
		s.brc31Sessions.Close()
	}
	if s.paymentGate != nil {
		s.paymentGate.close()
	}
	s.paidResults.close()
	channelRouteStates.Delete(s)
}
